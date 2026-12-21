package hub

import (
	"database/sql"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

var (
	unmatchedUsagePriceModels sync.Map
	normalizedUsageModels     sync.Map
)

const (
	taskRunUsageUnknownLabel      = "unknown"
	taskRunUsageProviderMaxLength = 32
	taskRunUsageModelMaxLength    = 128
)

var (
	taskRunUsageProviderPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	// taskRunUsageModelDisallowed matches what a stored model id may not
	// contain. Brackets and @ are allowed: real ids use them
	// (claude-opus-4-6[1m], Vertex claude-x@2025...).
	taskRunUsageModelDisallowed = regexp.MustCompile(`[^A-Za-z0-9._:/+@\[\]-]`)
)

// normalizeTaskRunUsageProvider and normalizeTaskRunUsageModel sanitize the
// VM-reported (untrusted) provider and model before they are stored and shown.
// A provider outside the allowed charset or length becomes "unknown". A model
// loses its disallowed characters and leading punctuation and is truncated to
// taskRunUsageModelMaxLength; it becomes "unknown" only when nothing is left.
// The reserved fold label "other" becomes "unknown" for both. An empty value
// means "not reported" and stays empty, so a session keeps its earlier provider
// and model and the costs API reports a never-reported one as "unknown".
// Pricing uses the raw model, never the sanitized one.
func normalizeTaskRunUsageProvider(provider string) string {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return ""
	}
	if len(provider) > taskRunUsageProviderMaxLength {
		return taskRunUsageUnknownLabel
	}
	if provider = strings.ToLower(provider); !taskRunUsageProviderPattern.MatchString(provider) || provider == taskRunAnalyticsCostBreakdownOther {
		return taskRunUsageUnknownLabel
	}
	return provider
}

func normalizeTaskRunUsageModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	model = strings.TrimLeft(taskRunUsageModelDisallowed.ReplaceAllString(model, ""), "._:/+@[]-")
	if len(model) > taskRunUsageModelMaxLength {
		model = model[:taskRunUsageModelMaxLength]
	}
	if model == "" || strings.EqualFold(model, taskRunAnalyticsCostBreakdownOther) {
		return taskRunUsageUnknownLabel
	}
	return model
}

type taskRunUsageSnapshot struct {
	SessionKey                             string
	InputTokens, OutputTokens, TotalTokens *int
	EstimatedCostUSD                       *float64
	Model                                  string
	ModelProvider                          string
	// Session-cumulative cache tokens; the bridge sends them only when the
	// gateway cannot price the model, since its own cost already covers cache.
	CacheReadTokens, CacheWriteTokens *int
}

func (s *Server) recordTaskRunUsage(clawID string, snapshot taskRunUsageSnapshot) error {
	if snapshot.SessionKey == "" || (snapshot.InputTokens == nil && snapshot.OutputTokens == nil && snapshot.TotalTokens == nil) {
		return nil
	}
	snapshot.ModelProvider = normalizeTaskRunUsageProvider(snapshot.ModelProvider)
	rawModel := strings.TrimSpace(snapshot.Model)
	snapshot.Model = normalizeTaskRunUsageModel(rawModel)
	if snapshot.Model != rawModel {
		if _, loaded := normalizedUsageModels.LoadOrStore(snapshot.Model, struct{}{}); !loaded {
			log.Printf("[usage] normalized model id %.128q -> %q", rawModel, snapshot.Model)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var tenant, runID, workspace, factory, workflow string
	if err = tx.QueryRow(`SELECT tr.tenant_id,tr.id,tr.workspace_name,tr.factory_name,tr.workflow_name FROM claws c JOIN task_runs tr ON tr.id=c.task_run_id AND tr.tenant_id=c.tenant_id WHERE c.id=?`, clawID).Scan(&tenant, &runID, &workspace, &factory, &workflow); err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	var oldIn, oldOut, oldTotal, comIn, comOut, comTotal int
	var oldCacheRead, oldCacheWrite sql.NullInt64
	var oldModel, oldProvider, oldUsageDay, note string
	var oldCost sql.NullFloat64
	var comCost float64
	var committed, run, estimated usageCostComponents
	var runEstimated bool
	oldSource := "gateway"
	err = tx.QueryRow(`SELECT model,model_provider,input_tokens,output_tokens,total_tokens,committed_input_tokens,committed_output_tokens,committed_total_tokens,committed_cost_usd,estimated_cost_usd,cost_source,usage_day,cache_read_tokens,cache_write_tokens,cost_note,
		committed_input_cost_usd,committed_output_cost_usd,committed_cache_read_tokens,committed_cache_write_tokens,committed_cache_read_cost_usd,committed_cache_write_cost_usd,
		run_input_cost_usd,run_output_cost_usd,run_cache_read_tokens,run_cache_write_tokens,run_cache_read_cost_usd,run_cache_write_cost_usd,run_cache_estimated,
		est_cache_read_tokens,est_cache_write_tokens,est_cache_read_cost_usd,est_cache_write_cost_usd
		FROM task_run_usage WHERE tenant_id=? AND run_id=? AND session_key=?`, tenant, runID, snapshot.SessionKey).Scan(
		&oldModel, &oldProvider, &oldIn, &oldOut, &oldTotal, &comIn, &comOut, &comTotal, &comCost, &oldCost, &oldSource, &oldUsageDay, &oldCacheRead, &oldCacheWrite, &note,
		&committed.input, &committed.output, &committed.readTokens, &committed.writeTokens, &committed.readCost, &committed.writeCost,
		&run.input, &run.output, &run.readTokens, &run.writeTokens, &run.readCost, &run.writeCost, &runEstimated,
		&estimated.readTokens, &estimated.writeTokens, &estimated.readCost, &estimated.writeCost)
	found := err == nil
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	in, out, total := oldIn, oldOut, oldTotal
	if snapshot.InputTokens != nil {
		in = *snapshot.InputTokens
	}
	if snapshot.OutputTokens != nil {
		out = *snapshot.OutputTokens
	}
	if snapshot.TotalTokens != nil {
		total = *snapshot.TotalTokens
	}
	// OpenClaw overwrites a session entry after each reply with that run's
	// totals. total_tokens is context occupancy, not billed token usage.
	newRun := !found || in != oldIn || out != oldOut
	// Cost-only corrections belong to the model and day originally charged,
	// and the bridge omits an unreported model or provider: both keep the
	// session's earlier value.
	// priceModel is what modelPrice sees: the raw reported id when this
	// snapshot's model applies, so sanitizing never drops a static price.
	effectiveModel, effectiveProvider := snapshot.Model, snapshot.ModelProvider
	priceModel := rawModel
	if found && (!newRun || effectiveModel == "") {
		effectiveModel = oldModel
		priceModel = oldModel
	}
	if found && (!newRun || effectiveProvider == "") {
		effectiveProvider = oldProvider
	}
	usageNow := s.reaperNow()
	ts := usageNow.UnixMilli()
	usageDay := oldUsageDay
	if newRun || usageDay == "" {
		usageDay = usageNow.UTC().Format("2006-01-02")
	}
	ledger := usageDailyBucket{tenant, workspace, factory, workflow}

	// Session counters only advance. NULL distinguishes an unknown cache from
	// a reported zero and lets gateway-priced sessions establish a baseline.
	cacheRead, cacheWrite := oldCacheRead.Int64, oldCacheWrite.Int64
	if snapshot.CacheReadTokens != nil {
		cacheRead = max(cacheRead, int64(*snapshot.CacheReadTokens))
	}
	if snapshot.CacheWriteTokens != nil {
		cacheWrite = max(cacheWrite, int64(*snapshot.CacheWriteTokens))
	}
	dRead, dWrite := cacheRead-oldCacheRead.Int64, cacheWrite-oldCacheWrite.Int64
	firstCounters := !oldCacheRead.Valid && !oldCacheWrite.Valid && (snapshot.CacheReadTokens != nil || snapshot.CacheWriteTokens != nil)
	// Counters first seen on a session with gateway-priced runs mix cache the
	// gateway already charged with earlier estimated runs, so they become a
	// baseline and those estimates stay in place. Any committed cost outside
	// the hub's own components came from the gateway.
	baseline := firstCounters && found && comCost-committed.totalCost() > 1e-9
	if baseline {
		// The baseline also hides this run's own cache, so a new run is
		// estimated like a cold session instead of being charged nothing.
		dRead, dWrite = 0, 0
	}
	cacheKnown := oldCacheRead.Valid || oldCacheWrite.Valid || firstCounters
	if firstCounters && !baseline && estimated.cacheCost() > 0 {
		// Reverse estimates in their original ledger buckets, including the
		// approximate classification of their otherwise exact input/output.
		if err := reverseUsageCacheEstimates(tx, ledger, runID, snapshot.SessionKey, ts); err != nil {
			return err
		}
		committed.subtract(estimated)
		comCost -= estimated.cacheCost()
		if runEstimated {
			oldCost.Float64 -= run.cacheCost()
			run.readTokens, run.writeTokens, run.readCost, run.writeCost = 0, 0, 0, 0
		}
		estimated = usageCostComponents{}
		runEstimated = false
		if strings.HasPrefix(note, "cache_estimate_x") {
			note = ""
		}
	}

	p, priced := modelPrice(tx, priceModel)
	var cost sql.NullFloat64
	source := oldSource
	gatewayCostUnknown := snapshot.EstimatedCostUSD != nil && *snapshot.EstimatedCostUSD == 0 && in+out > 0
	if snapshot.EstimatedCostUSD != nil && !gatewayCostUnknown {
		cost = sql.NullFloat64{Float64: *snapshot.EstimatedCostUSD, Valid: true}
		source = "gateway"
	} else if priced {
		cost = sql.NullFloat64{Float64: float64(in)*p.input + float64(out)*p.output, Valid: true}
		source = "hub_pricing"
	} else if effectiveModel != "" {
		if _, loaded := unmatchedUsagePriceModels.LoadOrStore(effectiveModel, struct{}{}); !loaded {
			log.Printf("[usage] no static price for model %s", effectiveModel)
		}
	}
	din, dout, dtotal, dcost, dapprox := 0, 0, 0, 0.0, 0.0
	if newRun {
		run, runEstimated = usageCostComponents{}, false
		din, dout, dtotal = in, out, in+out
		comIn += in
		comOut += out
		comTotal += in + out
		if cost.Valid {
			dcost = cost.Float64
			comCost += dcost
		}
		if source == "hub_pricing" && cost.Valid {
			run.input, run.output = float64(in)*p.input, float64(out)*p.output
			committed.add(run)
		}
	} else if source == "gateway" && cost.Valid && (oldSource != "gateway" || !oldCost.Valid || cost.Float64 != oldCost.Float64) {
		// A gateway correction replaces only this run's hub contribution.
		dcost = cost.Float64
		if oldCost.Valid {
			dcost -= oldCost.Float64
		}
		comCost += dcost
		committed.subtract(run)
		if runEstimated {
			estimated.subtract(usageCostComponents{readTokens: run.readTokens, writeTokens: run.writeTokens, readCost: run.readCost, writeCost: run.writeCost})
			dapprox -= run.totalCost()
			dRead -= run.readTokens
			dWrite -= run.writeTokens
			if err := adjustUsageCacheEstimate(tx, tenant, runID, snapshot.SessionKey, usageDay, effectiveModel, run, -1); err != nil {
				return err
			}
		}
		run, runEstimated = usageCostComponents{}, false
		if estimated.cacheCost() <= 0 && strings.HasPrefix(note, "cache_estimate_x") {
			note = ""
		}
	} else {
		cost, source = oldCost, oldSource
	}
	var newEstimate usageCostComponents
	if source == "hub_pricing" && cost.Valid && priced {
		cache := usageCostComponents{}
		if cacheKnown && !(baseline && newRun) {
			cache = usageCostComponents{readTokens: dRead, writeTokens: dWrite, readCost: float64(dRead) * p.cacheRead, writeCost: float64(dWrite) * p.cacheWrite}
		} else if newRun {
			ratio, w, err := s.fallbackCacheRatios(tx, priceModel, usageNow)
			if err != nil {
				return err
			}
			cache = estimateUsageCache((run.input+run.output)*(ratio-1), w, p)
			estimated.add(cache)
			runEstimated = cache.cacheCost() > 0
			dRead, dWrite = cache.readTokens, cache.writeTokens
			if runEstimated {
				newEstimate = cache
				newEstimate.input, newEstimate.output = run.input, run.output
				dapprox += newEstimate.totalCost()
			}
		}
		run.add(cache)
		committed.add(cache)
		cost.Float64 += cache.cacheCost()
		dcost += cache.cacheCost()
		comCost += cache.cacheCost()
	}
	approximate := estimated.cacheCost() > 0 || note != ""
	storedRead := sql.NullInt64{Int64: cacheRead, Valid: cacheKnown}
	storedWrite := sql.NullInt64{Int64: cacheWrite, Valid: cacheKnown}
	_, err = tx.Exec(`INSERT INTO task_run_usage(id,tenant_id,run_id,session_key,model,model_provider,input_tokens,output_tokens,total_tokens,committed_input_tokens,committed_output_tokens,committed_total_tokens,committed_cost_usd,estimated_cost_usd,cost_source,usage_day,cache_read_tokens,cache_write_tokens,first_seen_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(tenant_id,run_id,session_key) DO UPDATE SET model=excluded.model,model_provider=excluded.model_provider,input_tokens=excluded.input_tokens,output_tokens=excluded.output_tokens,total_tokens=excluded.total_tokens,committed_input_tokens=excluded.committed_input_tokens,committed_output_tokens=excluded.committed_output_tokens,committed_total_tokens=excluded.committed_total_tokens,committed_cost_usd=excluded.committed_cost_usd,estimated_cost_usd=excluded.estimated_cost_usd,cost_source=excluded.cost_source,usage_day=excluded.usage_day,cache_read_tokens=excluded.cache_read_tokens,cache_write_tokens=excluded.cache_write_tokens,updated_at=excluded.updated_at`, uuid.NewString(), tenant, runID, snapshot.SessionKey, effectiveModel, effectiveProvider, in, out, total, comIn, comOut, comTotal, comCost, nullFloat(cost), source, usageDay, storedRead, storedWrite, ts, ts)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE task_run_usage SET committed_input_cost_usd=?,committed_output_cost_usd=?,committed_cache_read_tokens=?,committed_cache_write_tokens=?,committed_cache_read_cost_usd=?,committed_cache_write_cost_usd=?,
		run_input_cost_usd=?,run_output_cost_usd=?,run_cache_read_tokens=?,run_cache_write_tokens=?,run_cache_read_cost_usd=?,run_cache_write_cost_usd=?,run_cache_estimated=?,
		est_cache_read_tokens=?,est_cache_write_tokens=?,est_cache_cost_usd=?,est_cache_read_cost_usd=?,est_cache_write_cost_usd=?,cost_approximate=?,cost_note=?
		WHERE tenant_id=? AND run_id=? AND session_key=?`,
		committed.input, committed.output, committed.readTokens, committed.writeTokens, committed.readCost, committed.writeCost,
		run.input, run.output, run.readTokens, run.writeTokens, run.readCost, run.writeCost, boolInt(runEstimated),
		estimated.readTokens, estimated.writeTokens, estimated.cacheCost(), estimated.readCost, estimated.writeCost, boolInt(approximate), note, tenant, runID, snapshot.SessionKey)
	if err != nil {
		return err
	}
	if newEstimate.cacheCost() > 0 {
		if err := adjustUsageCacheEstimate(tx, tenant, runID, snapshot.SessionKey, usageDay, effectiveModel, newEstimate, 1); err != nil {
			return err
		}
	}
	if err := ledger.add(tx, usageDay, effectiveModel, din, dout, dtotal, dRead, dWrite, dcost, dapprox, ts); err != nil {
		return err
	}
	// The same deltas per provider and model, so per-model sums equal the
	// ledger's whichever model the session ran each turn on. Cost-only
	// corrections stay on the originally charged model, as in the ledger.
	if err := addTaskRunUsageModelDelta(tx, tenant, runID, snapshot.SessionKey, effectiveProvider, effectiveModel, din, dout, dtotal, dcost, dapprox, ts); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE task_run_summaries SET input_tokens=(SELECT COALESCE(SUM(committed_input_tokens),0) FROM task_run_usage WHERE tenant_id=? AND run_id=?),output_tokens=(SELECT COALESCE(SUM(committed_output_tokens),0) FROM task_run_usage WHERE tenant_id=? AND run_id=?),total_tokens=(SELECT COALESCE(SUM(committed_total_tokens),0) FROM task_run_usage WHERE tenant_id=? AND run_id=?),estimated_cost_usd=(SELECT COALESCE(SUM(committed_cost_usd),0) FROM task_run_usage WHERE tenant_id=? AND run_id=?),cost_approximate=EXISTS(SELECT 1 FROM task_run_usage u WHERE u.tenant_id=task_run_summaries.tenant_id AND u.run_id=task_run_summaries.run_id AND u.cost_approximate=1),usage_updated_at=? WHERE tenant_id=? AND run_id=?`, tenant, runID, tenant, runID, tenant, runID, tenant, runID, ts, tenant, runID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// addTaskRunUsageModelDelta adds one heartbeat's usage deltas to the
// session's row for provider and model. All-zero deltas write nothing.
func addTaskRunUsageModelDelta(tx *sql.Tx, tenant, runID, session, provider, model string, in, out, total int, cost, approximate float64, ts int64) error {
	if in == 0 && out == 0 && total == 0 && cost == 0 && approximate == 0 {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO task_run_usage_models(tenant_id,run_id,session_key,model_provider,model,input_tokens,output_tokens,total_tokens,cost_usd,approx_cost_usd,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(tenant_id,run_id,session_key,model_provider,model) DO UPDATE SET input_tokens=input_tokens+excluded.input_tokens,output_tokens=output_tokens+excluded.output_tokens,total_tokens=total_tokens+excluded.total_tokens,cost_usd=cost_usd+excluded.cost_usd,approx_cost_usd=approx_cost_usd+excluded.approx_cost_usd,updated_at=excluded.updated_at`,
		tenant, runID, session, provider, model, in, out, total, cost, approximate, ts)
	return err
}

func nullFloat(v sql.NullFloat64) interface{} {
	if v.Valid {
		return v.Float64
	}
	return nil
}

type tokenPrices struct{ input, output, cacheRead, cacheWrite float64 }

// modelPrice looks up per-token prices in the seeded model_prices table.
// Gateway model ids are matched loosely: lowercased, provider prefixes
// stripped, and the longest seeded model name that prefixes the id wins.
func modelPrice(tx *sql.Tx, model string) (tokenPrices, bool) {
	model = normalizedUsageModel(model)
	var p tokenPrices
	if model == "" {
		return p, false
	}
	err := tx.QueryRow(`SELECT input_cost_per_token,output_cost_per_token,cache_read_cost_per_token,cache_write_cost_per_token FROM model_prices WHERE ? LIKE model || '%' ORDER BY length(model) DESC LIMIT 1`, model).Scan(&p.input, &p.output, &p.cacheRead, &p.cacheWrite)
	return p, err == nil
}

// taskRunPrice estimates a run's cost from its input and output tokens.
func taskRunPrice(tx *sql.Tx, model string, in, out int) (float64, bool) {
	p, ok := modelPrice(tx, model)
	if !ok {
		return 0, false
	}
	return float64(in)*p.input + float64(out)*p.output, true
}

// backfillZeroGatewayUsageCostV1 prices usage rows that stored the gateway's
// $0 for a model OpenClaw could not price, before recordTaskRunUsage learned to
// fall back to model_prices. Every run in such a session reported $0, so the
// committed tokens are priced as a whole; the delta lands in the session's
// last usage_day bucket. Rows whose model has no hub price stay untouched.
func backfillZeroGatewayUsageCostV1(db *sql.DB) error {
	const migration = "zero_gateway_usage_cost_v1"
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS hub_migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("create hub migrations: %w", err)
	}
	var applied int
	if err := db.QueryRow(`SELECT COUNT(*) FROM hub_migrations WHERE name=?`, migration).Scan(&applied); err != nil {
		return fmt.Errorf("check zero gateway cost backfill: %w", err)
	}
	if applied > 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	type zeroCostRow struct {
		id, tenant, runID, model, usageDay string
		workspace, factory, workflow       string
		in, out, comIn, comOut             int
		updatedAt                          int64
	}
	rows, err := tx.Query(`SELECT u.id,u.tenant_id,u.run_id,u.model,u.usage_day,tr.workspace_name,tr.factory_name,tr.workflow_name,u.input_tokens,u.output_tokens,u.committed_input_tokens,u.committed_output_tokens,u.updated_at
		FROM task_run_usage u JOIN task_runs tr ON tr.id=u.run_id AND tr.tenant_id=u.tenant_id
		WHERE u.cost_source='gateway' AND COALESCE(u.estimated_cost_usd,0)=0 AND u.committed_cost_usd=0 AND u.committed_input_tokens+u.committed_output_tokens>0`)
	if err != nil {
		return fmt.Errorf("select zero gateway cost usage: %w", err)
	}
	var pending []zeroCostRow
	for rows.Next() {
		var r zeroCostRow
		if err := rows.Scan(&r.id, &r.tenant, &r.runID, &r.model, &r.usageDay, &r.workspace, &r.factory, &r.workflow, &r.in, &r.out, &r.comIn, &r.comOut, &r.updatedAt); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	runs := map[[2]string]bool{}
	for _, r := range pending {
		committed, ok := taskRunPrice(tx, r.model, r.comIn, r.comOut)
		if !ok {
			continue
		}
		last, _ := taskRunPrice(tx, r.model, r.in, r.out)
		if _, err := tx.Exec(`UPDATE task_run_usage SET estimated_cost_usd=?,committed_cost_usd=?,cost_source='hub_pricing' WHERE id=?`, last, committed, r.id); err != nil {
			return fmt.Errorf("backfill usage cost: %w", err)
		}
		day := r.usageDay
		if day == "" {
			day = time.UnixMilli(r.updatedAt).UTC().Format("2006-01-02")
		}
		if _, err := tx.Exec(`INSERT INTO usage_daily(tenant_id,day,workspace_name,factory_name,workflow_name,model,input_tokens,output_tokens,total_tokens,cost_usd,updated_at) VALUES(?,?,?,?,?,?,0,0,0,?,?) ON CONFLICT(tenant_id,day,workspace_name,factory_name,workflow_name,model) DO UPDATE SET cost_usd=cost_usd+excluded.cost_usd,updated_at=excluded.updated_at`, r.tenant, day, r.workspace, r.factory, r.workflow, r.model, committed, now().UnixMilli()); err != nil {
			return fmt.Errorf("backfill usage_daily cost: %w", err)
		}
		runs[[2]string{r.tenant, r.runID}] = true
	}
	for k := range runs {
		if _, err := tx.Exec(`UPDATE task_run_summaries SET estimated_cost_usd=(SELECT COALESCE(SUM(committed_cost_usd),0) FROM task_run_usage WHERE tenant_id=? AND run_id=?),cost_approximate=EXISTS(SELECT 1 FROM task_run_usage u WHERE u.tenant_id=task_run_summaries.tenant_id AND u.run_id=task_run_summaries.run_id AND (u.cost_approximate=1 OR u.cost_note!='')) WHERE tenant_id=? AND run_id=?`, k[0], k[1], k[0], k[1]); err != nil {
			return fmt.Errorf("backfill run summary cost: %w", err)
		}
	}
	if len(runs) > 0 {
		log.Printf("[usage] zero gateway cost backfill: priced %d run(s)", len(runs))
	}
	if _, err := tx.Exec(`INSERT INTO hub_migrations(name, applied_at) VALUES(?, ?) ON CONFLICT(name) DO NOTHING`, migration, now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// sonnet55CacheMultiplier is the measured ratio between the full cost
// (input, output, cache read, cache write) and the input/output-only cost of
// 387 claude-sonnet-5-5 replies recovered from Faster checkpoint WALs on
// 2026-10-09. Runs before the bridge reported cache tokens only had their
// input/output priced, so their cost is scaled by it.
const sonnet55CacheMultiplier = 20.2

// backfillSonnet55CacheEstimateV1 scales the input/output-only hub estimate
// of claude-sonnet-5-5 sessions that never reported cache tokens by
// sonnet55CacheMultiplier, and tags them with cost_note so the estimate stays
// distinguishable from a priced cost.
func backfillSonnet55CacheEstimateV1(db *sql.DB) error {
	const migration = "sonnet55_cache_estimate_v1"
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS hub_migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("create hub migrations: %w", err)
	}
	var applied int
	if err := db.QueryRow(`SELECT COUNT(*) FROM hub_migrations WHERE name=?`, migration).Scan(&applied); err != nil {
		return fmt.Errorf("check sonnet-5-5 cache estimate backfill: %w", err)
	}
	if applied > 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	type estimateRow struct {
		id, tenant, runID, model, usageDay string
		workspace, factory, workflow       string
		committed                          float64
		estimated                          sql.NullFloat64
	}
	rows, err := tx.Query(`SELECT u.id,u.tenant_id,u.run_id,u.model,u.usage_day,tr.workspace_name,tr.factory_name,tr.workflow_name,u.committed_cost_usd,u.estimated_cost_usd
		FROM task_run_usage u JOIN task_runs tr ON tr.id=u.run_id AND tr.tenant_id=u.tenant_id
		WHERE u.cost_source='hub_pricing' AND u.cost_note='' AND u.cache_read_tokens IS NULL AND u.cache_write_tokens IS NULL AND u.committed_cost_usd>0 AND lower(u.model) LIKE '%claude-sonnet-5-5%'`)
	if err != nil {
		return fmt.Errorf("select sonnet-5-5 usage without cache: %w", err)
	}
	var pending []estimateRow
	for rows.Next() {
		var r estimateRow
		if err := rows.Scan(&r.id, &r.tenant, &r.runID, &r.model, &r.usageDay, &r.workspace, &r.factory, &r.workflow, &r.committed, &r.estimated); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	note := fmt.Sprintf("cache_estimate_x%.1f", sonnet55CacheMultiplier)
	runs := map[[2]string]bool{}
	for _, r := range pending {
		committed := r.committed * sonnet55CacheMultiplier
		estimated := r.estimated
		if estimated.Valid {
			estimated.Float64 *= sonnet55CacheMultiplier
		}
		if _, err := tx.Exec(`UPDATE task_run_usage SET committed_cost_usd=?,estimated_cost_usd=?,cost_note=?,cost_approximate=1 WHERE id=?`, committed, nullFloat(estimated), note, r.id); err != nil {
			return fmt.Errorf("apply sonnet-5-5 cache estimate: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO usage_daily(tenant_id,day,workspace_name,factory_name,workflow_name,model,input_tokens,output_tokens,total_tokens,cost_usd,updated_at) VALUES(?,?,?,?,?,?,0,0,0,?,?) ON CONFLICT(tenant_id,day,workspace_name,factory_name,workflow_name,model) DO UPDATE SET cost_usd=cost_usd+excluded.cost_usd,updated_at=excluded.updated_at`, r.tenant, r.usageDay, r.workspace, r.factory, r.workflow, r.model, committed-r.committed, now().UnixMilli()); err != nil {
			return fmt.Errorf("apply sonnet-5-5 cache estimate to usage_daily: %w", err)
		}
		runs[[2]string{r.tenant, r.runID}] = true
	}
	for k := range runs {
		if _, err := tx.Exec(`UPDATE task_run_summaries SET estimated_cost_usd=(SELECT COALESCE(SUM(committed_cost_usd),0) FROM task_run_usage WHERE tenant_id=? AND run_id=?),cost_approximate=EXISTS(SELECT 1 FROM task_run_usage u WHERE u.tenant_id=task_run_summaries.tenant_id AND u.run_id=task_run_summaries.run_id AND (u.cost_approximate=1 OR u.cost_note!='')) WHERE tenant_id=? AND run_id=?`, k[0], k[1], k[0], k[1]); err != nil {
			return fmt.Errorf("apply sonnet-5-5 cache estimate to summary: %w", err)
		}
	}
	if len(runs) > 0 {
		log.Printf("[usage] sonnet-5-5 cache estimate backfill: scaled %d run(s) by %.1fx", len(runs), sonnet55CacheMultiplier)
	}
	if _, err := tx.Exec(`INSERT INTO hub_migrations(name, applied_at) VALUES(?, ?) ON CONFLICT(name) DO NOTHING`, migration, now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// sonnet55CacheMultiplierV2 replaces sonnet55CacheMultiplier: it is the
// aggregate full-to-input/output cost ratio of the first 8 claude-sonnet-5-5
// runs that reported cache tokens live (2026-10-09..13), measured on the same
// basis the estimate is applied to. The WAL sample behind v1 covered ~11% of
// replies and overstated it.
const sonnet55CacheMultiplierV2 = 6.5

// recalibrateSonnet55CacheEstimateV2 rescales rows estimated by
// backfillSonnet55CacheEstimateV1 from sonnet55CacheMultiplier to
// sonnet55CacheMultiplierV2.
func recalibrateSonnet55CacheEstimateV2(db *sql.DB) error {
	const migration = "sonnet55_cache_estimate_v2"
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS hub_migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("create hub migrations: %w", err)
	}
	var applied int
	if err := db.QueryRow(`SELECT COUNT(*) FROM hub_migrations WHERE name=?`, migration).Scan(&applied); err != nil {
		return fmt.Errorf("check sonnet-5-5 cache estimate recalibration: %w", err)
	}
	if applied > 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	oldNote := fmt.Sprintf("cache_estimate_x%.1f", sonnet55CacheMultiplier)
	newNote := fmt.Sprintf("cache_estimate_x%.1f", sonnet55CacheMultiplierV2)
	scale := sonnet55CacheMultiplierV2 / sonnet55CacheMultiplier
	type estimateRow struct {
		id, tenant, runID, model, usageDay string
		workspace, factory, workflow       string
		committed                          float64
		estimated                          sql.NullFloat64
	}
	rows, err := tx.Query(`SELECT u.id,u.tenant_id,u.run_id,u.model,u.usage_day,tr.workspace_name,tr.factory_name,tr.workflow_name,u.committed_cost_usd,u.estimated_cost_usd
		FROM task_run_usage u JOIN task_runs tr ON tr.id=u.run_id AND tr.tenant_id=u.tenant_id WHERE u.cost_note=?`, oldNote)
	if err != nil {
		return fmt.Errorf("select sonnet-5-5 cache estimates: %w", err)
	}
	var pending []estimateRow
	for rows.Next() {
		var r estimateRow
		if err := rows.Scan(&r.id, &r.tenant, &r.runID, &r.model, &r.usageDay, &r.workspace, &r.factory, &r.workflow, &r.committed, &r.estimated); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	runs := map[[2]string]bool{}
	for _, r := range pending {
		committed := r.committed * scale
		estimated := r.estimated
		if estimated.Valid {
			estimated.Float64 *= scale
		}
		if _, err := tx.Exec(`UPDATE task_run_usage SET committed_cost_usd=?,estimated_cost_usd=?,cost_note=?,cost_approximate=1 WHERE id=?`, committed, nullFloat(estimated), newNote, r.id); err != nil {
			return fmt.Errorf("recalibrate sonnet-5-5 cache estimate: %w", err)
		}
		if _, err := tx.Exec(`UPDATE usage_daily SET cost_usd=cost_usd+?,updated_at=? WHERE tenant_id=? AND day=? AND workspace_name=? AND factory_name=? AND workflow_name=? AND model=?`, committed-r.committed, now().UnixMilli(), r.tenant, r.usageDay, r.workspace, r.factory, r.workflow, r.model); err != nil {
			return fmt.Errorf("recalibrate sonnet-5-5 cache estimate in usage_daily: %w", err)
		}
		runs[[2]string{r.tenant, r.runID}] = true
	}
	for k := range runs {
		if _, err := tx.Exec(`UPDATE task_run_summaries SET estimated_cost_usd=(SELECT COALESCE(SUM(committed_cost_usd),0) FROM task_run_usage WHERE tenant_id=? AND run_id=?),cost_approximate=EXISTS(SELECT 1 FROM task_run_usage u WHERE u.tenant_id=task_run_summaries.tenant_id AND u.run_id=task_run_summaries.run_id AND (u.cost_approximate=1 OR u.cost_note!='')) WHERE tenant_id=? AND run_id=?`, k[0], k[1], k[0], k[1]); err != nil {
			return fmt.Errorf("recalibrate sonnet-5-5 run summary: %w", err)
		}
	}
	if len(runs) > 0 {
		log.Printf("[usage] sonnet-5-5 cache estimate recalibrated: %d run(s) from %.1fx to %.1fx", len(runs), sonnet55CacheMultiplier, sonnet55CacheMultiplierV2)
	}
	if _, err := tx.Exec(`INSERT INTO hub_migrations(name, applied_at) VALUES(?, ?) ON CONFLICT(name) DO NOTHING`, migration, now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// backfillTaskRunUsageModelsV1 gives every session recorded before
// task_run_usage_models one per-model row holding its committed counters.
// Exact: before per-stage model switching a session ran on one model. The
// approximate share follows the session flag the costs breakdown read before.
func backfillTaskRunUsageModelsV1(db *sql.DB) error {
	const migration = "task_run_usage_models_v1"
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS hub_migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("create hub migrations: %w", err)
	}
	var applied int
	if err := db.QueryRow(`SELECT COUNT(*) FROM hub_migrations WHERE name=?`, migration).Scan(&applied); err != nil {
		return fmt.Errorf("check task run usage models backfill: %w", err)
	}
	if applied > 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO task_run_usage_models(tenant_id,run_id,session_key,model_provider,model,input_tokens,output_tokens,total_tokens,cost_usd,approx_cost_usd,updated_at)
		SELECT tenant_id,run_id,session_key,model_provider,model,committed_input_tokens,committed_output_tokens,committed_total_tokens,committed_cost_usd,CASE WHEN cost_approximate=1 THEN committed_cost_usd ELSE 0 END,updated_at
		FROM task_run_usage WHERE true
		ON CONFLICT(tenant_id,run_id,session_key,model_provider,model) DO NOTHING`); err != nil {
		return fmt.Errorf("backfill task run usage models: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO hub_migrations(name,applied_at) VALUES(?,?) ON CONFLICT(name) DO NOTHING`, migration, now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}
