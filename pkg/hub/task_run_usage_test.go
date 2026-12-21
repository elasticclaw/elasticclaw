package hub

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	"github.com/google/uuid"
	"nhooyr.io/websocket/wsjson"
)

func newUsageTestServer(t *testing.T) (*Server, *sql.DB, string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "hub.db")+"?_pragma=foreign_keys(on)")
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	// The production migration enables foreign keys; this minimal fixture does
	// not need the attempt row referenced by task_runs.
	if _, err := db.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	clawID, runID := "claw-usage", "run-usage"
	if _, err := db.Exec(`INSERT INTO task_runs(id,tenant_id,initial_attempt_id,run_kind,owner_type,claw_id,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, runID, "tenant", uuid.NewString(), "code_task", "manual", clawID, 0, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,template,status,task_run_id,created_at) VALUES(?,?,?,?,?,?,?)`, clawID, "tenant", "claw", "base", "connected", runID, now()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO task_run_summaries(id,tenant_id,run_id,status,phase,started_at,last_event_at,materialized_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, uuid.NewString(), "tenant", runID, "running", "claimed", 0, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: db}
	stopBackgroundOnCleanup(t, s)
	return s, db, clawID
}

func ptr[T any](v T) *T { return &v }

func usageSnapshot(session string, in, out, total int, model string) taskRunUsageSnapshot {
	return taskRunUsageSnapshot{SessionKey: session, InputTokens: ptr(in), OutputTokens: ptr(out), TotalTokens: ptr(total), Model: model}
}

func queryUsageDaily(t *testing.T, db *sql.DB) (in, out, total int, cost float64) {
	t.Helper()
	day := time.Now().UTC().Format("2006-01-02")
	if err := db.QueryRow(`SELECT input_tokens,output_tokens,total_tokens,cost_usd FROM usage_daily WHERE tenant_id='tenant' AND day=?`, day).Scan(&in, &out, &total, &cost); err != nil {
		t.Fatal(err)
	}
	return
}

func TestTaskRunUsageRecordsEachRunAndIgnoresContextTotal(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	run1 := usageSnapshot("a", 10_000, 1_000, 99_999, "claude-sonnet-4-6")
	run1.EstimatedCostUSD = ptr(0.05)
	run2 := usageSnapshot("a", 50_000, 2_000, 7, "claude-sonnet-4-6")
	run2.EstimatedCostUSD = ptr(0.20)
	for _, snap := range []taskRunUsageSnapshot{run1, run1, run2} { // repeated heartbeat
		if err := s.recordTaskRunUsage(claw, snap); err != nil {
			t.Fatal(err)
		}
	}
	var initialIn, initialOut int
	var initialCost float64
	if err := db.QueryRow(`SELECT input_tokens,output_tokens,estimated_cost_usd FROM task_run_summaries WHERE run_id='run-usage'`).Scan(&initialIn, &initialOut, &initialCost); err != nil {
		t.Fatal(err)
	}
	if initialIn != 60_000 || initialOut != 3_000 || initialCost != 0.25 {
		t.Fatalf("first two runs = %d/%d cost=%v, want 60000/3000 cost=0.25", initialIn, initialOut, initialCost)
	}
	// This run's raw total grows from run2's 7, but it is still a distinct
	// per-reply total rather than a cumulative counter.
	run3 := usageSnapshot("a", 60_000, 2_500, 60_000, "claude-sonnet-4-6")
	run3.EstimatedCostUSD = ptr(0.30)
	run4 := usageSnapshot("a", 5_000, 500, 123_456, "claude-sonnet-4-6")
	run4.EstimatedCostUSD = ptr(0.01)
	for _, snap := range []taskRunUsageSnapshot{run3, run4, usageSnapshot("b", 3_000, 300, 42, "claude-sonnet-4-6")} {
		if err := s.recordTaskRunUsage(claw, snap); err != nil {
			t.Fatal(err)
		}
	}
	var in, out, total int
	var cost float64
	if err := db.QueryRow(`SELECT input_tokens,output_tokens,total_tokens,estimated_cost_usd FROM task_run_summaries WHERE run_id='run-usage'`).Scan(&in, &out, &total, &cost); err != nil {
		t.Fatal(err)
	}
	// Each changed input/output snapshot is a complete run. Raw total_tokens
	// is context occupancy and is deliberately absent from these sums.
	if in != 128_000 || out != 6_300 || total != 134_300 {
		t.Fatalf("summary = %d/%d/%d, want 128000/6300/134300", in, out, total)
	}
	const wantCost = 0.64775 // $0.56 gateway costs + $0.0135 IO at the default 6.5x ratio.
	if math.Abs(cost-wantCost) > 1e-6 {
		t.Fatalf("summary cost = %v, want %v", cost, wantCost)
	}
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM task_run_usage`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("usage rows=%d, want 2", rows)
	}
	din, dout, dtotal, dailyCost := queryUsageDaily(t, db)
	if din != 128_000 || dout != 6_300 || dtotal != 134_300 {
		t.Fatalf("usage_daily = %d/%d/%d, want 128000/6300/134300", din, dout, dtotal)
	}
	if math.Abs(dailyCost-wantCost) > 1e-6 {
		t.Fatalf("usage_daily cost = %v, want %v", dailyCost, wantCost)
	}
}

func TestTaskRunUsageGatewayCostSurvivesCostlessHeartbeat(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	const model = "anthropic/claude-sonnet-5-20260203"
	if err := s.recordTaskRunUsage(claw, usageSnapshot("a", 1_000_000, 1_000_000, 2_000_000, model)); err != nil {
		t.Fatal(err)
	}
	snap := usageSnapshot("a", 1_000_000, 1_000_000, 9, model)
	snap.EstimatedCostUSD = ptr(3.0)
	if err := s.recordTaskRunUsage(claw, snap); err != nil {
		t.Fatal(err)
	}
	var cost, committedCost float64
	var source string
	if err := db.QueryRow(`SELECT estimated_cost_usd,cost_source FROM task_run_usage WHERE session_key='a'`).Scan(&cost, &source); err != nil {
		t.Fatal(err)
	}
	// claude-sonnet-5 prices the omitted-cost run at $18, then the gateway
	// correction replaces rather than adds to that amount.
	if cost != 3 {
		t.Fatalf("estimated cost = %v, want 3", cost)
	}
	if source != "gateway" {
		t.Fatalf("cost_source = %q, want gateway", source)
	}
	if err := s.recordTaskRunUsage(claw, usageSnapshot("a", 1_000_000, 1_000_000, 10, model)); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT estimated_cost_usd,cost_source FROM task_run_usage WHERE session_key='a'`).Scan(&cost, &source); err != nil {
		t.Fatal(err)
	}
	if cost != 3 || source != "gateway" {
		t.Fatalf("omitted-cost heartbeat changed stored cost to %v/%q, want 3/gateway", cost, source)
	}
	if err := db.QueryRow(`SELECT committed_cost_usd FROM task_run_usage WHERE session_key='a'`).Scan(&committedCost); err != nil {
		t.Fatal(err)
	}
	if committedCost != 3 {
		t.Fatalf("omitted-cost heartbeat changed committed cost to %v, want 3", committedCost)
	}
	if err := db.QueryRow(`SELECT estimated_cost_usd FROM task_run_summaries WHERE run_id='run-usage'`).Scan(&cost); err != nil {
		t.Fatal(err)
	}
	if cost != 3 {
		t.Fatalf("summary cost = %v, want 3", cost)
	}
	_, _, _, dailyCost := queryUsageDaily(t, db)
	if dailyCost != 3 {
		t.Fatalf("usage_daily cost = %v, want 3", dailyCost)
	}
}

func TestTaskRunUsageCrossDayCostCorrectionUsesOriginalDay(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	day1 := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	s.nowFunc = func() time.Time { return day1 }
	// Session A's hub estimate is recorded on day 1.
	if err := s.recordTaskRunUsage(claw, usageSnapshot("a", 1_000_000, 1_000_000, 2_000_000, "claude-sonnet-5")); err != nil {
		t.Fatal(err)
	}
	// Session B records unrelated real spend in the same dimensions on day 2.
	s.nowFunc = func() time.Time { return day2 }
	b := usageSnapshot("b", 100, 50, 150, "claude-sonnet-5")
	b.EstimatedCostUSD = ptr(7.0)
	if err := s.recordTaskRunUsage(claw, b); err != nil {
		t.Fatal(err)
	}
	// A's lower gateway cost must correct its original bucket in full.
	snap := usageSnapshot("a", 1_000_000, 1_000_000, 2_000_000, "claude-sonnet-5")
	snap.EstimatedCostUSD = ptr(3.0)
	if err := s.recordTaskRunUsage(claw, snap); err != nil {
		t.Fatal(err)
	}
	var day1Cost, day2Cost, total float64
	if err := db.QueryRow(`SELECT cost_usd FROM usage_daily WHERE tenant_id='tenant' AND day=?`, day1.Format("2006-01-02")).Scan(&day1Cost); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT cost_usd FROM usage_daily WHERE tenant_id='tenant' AND day=?`, day2.Format("2006-01-02")).Scan(&day2Cost); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT SUM(cost_usd) FROM usage_daily WHERE tenant_id='tenant'`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if day1Cost != 3 || day2Cost != 7 || total != 10 {
		t.Fatalf("daily costs day1/day2/total = %v/%v/%v, want 3/7/10", day1Cost, day2Cost, total)
	}
}

func TestTaskRunUsageKeepsLastNonEmptyModel(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	if err := s.recordTaskRunUsage(claw, usageSnapshot("a", 10, 5, 15, "claude-sonnet-5")); err != nil {
		t.Fatal(err)
	}
	if err := s.recordTaskRunUsage(claw, usageSnapshot("a", 10, 5, 15, "")); err != nil {
		t.Fatal(err)
	}
	var model string
	if err := db.QueryRow(`SELECT model FROM task_run_usage WHERE session_key='a'`).Scan(&model); err != nil {
		t.Fatal(err)
	}
	if model != "claude-sonnet-5" {
		t.Fatalf("model = %q, want claude-sonnet-5", model)
	}
}

// The bridge omits an unreported model and provider: a later heartbeat must
// keep the session's provider next to its model, or costs show unknown/<model>.
func TestTaskRunUsageKeepsLastNonEmptyModelProvider(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	first := usageSnapshot("a", 10, 5, 15, "gpt-5.5")
	first.ModelProvider = "openai"
	steps := []struct {
		name                    string
		snap                    taskRunUsageSnapshot
		wantModel, wantProvider string
	}{
		{"reported", first, "gpt-5.5", "openai"},
		{"new run without model or provider", usageSnapshot("a", 20, 8, 28, ""), "gpt-5.5", "openai"},
		{"cost-only without provider", taskRunUsageSnapshot{SessionKey: "a", InputTokens: ptr(20), OutputTokens: ptr(8), TotalTokens: ptr(28), EstimatedCostUSD: ptr(0.5)}, "gpt-5.5", "openai"},
		{"new run with new provider", taskRunUsageSnapshot{SessionKey: "a", InputTokens: ptr(30), OutputTokens: ptr(9), TotalTokens: ptr(39), Model: "claude-sonnet-5", ModelProvider: "anthropic"}, "claude-sonnet-5", "anthropic"},
	}
	for _, step := range steps {
		if err := s.recordTaskRunUsage(claw, step.snap); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		var model, provider string
		if err := db.QueryRow(`SELECT model,model_provider FROM task_run_usage WHERE session_key='a'`).Scan(&model, &provider); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if model != step.wantModel || provider != step.wantProvider {
			t.Fatalf("%s: stored %q/%q, want %q/%q", step.name, provider, model, step.wantProvider, step.wantModel)
		}
	}
}

func TestTaskRunUsageAttributesChangedRunToNewModel(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	if err := s.recordTaskRunUsage(claw, usageSnapshot("a", 10, 5, 15, "claude-sonnet-5")); err != nil {
		t.Fatal(err)
	}
	if err := s.recordTaskRunUsage(claw, usageSnapshot("a", 20, 8, 28, "gpt-5-mini")); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT model,input_tokens,output_tokens FROM usage_daily WHERE tenant_id='tenant' ORDER BY model`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string][2]int{}
	for rows.Next() {
		var model string
		var in, out int
		if err := rows.Scan(&model, &in, &out); err != nil {
			t.Fatal(err)
		}
		got[model] = [2]int{in, out}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got["claude-sonnet-5"] != [2]int{10, 5} || got["gpt-5-mini"] != [2]int{20, 8} {
		t.Fatalf("usage_daily attribution = %#v, want separate old and new model rows", got)
	}
}

func TestTaskRunUsageCostCorrectionTargetsOriginalModelBucket(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	// Run recorded under sonnet with a hub_pricing estimate (no gateway cost).
	if err := s.recordTaskRunUsage(claw, usageSnapshot("a", 100, 40, 140, "claude-sonnet-5")); err != nil {
		t.Fatal(err)
	}
	// Same-token correction arrives with a gateway cost under a different
	// model name: the delta must hit the sonnet bucket, not open an opus one.
	correction := usageSnapshot("a", 100, 40, 140, "claude-opus-4-8")
	correction.EstimatedCostUSD = ptr(0.0001)
	if err := s.recordTaskRunUsage(claw, correction); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT model,cost_usd FROM usage_daily WHERE tenant_id='tenant'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]float64{}
	for rows.Next() {
		var model string
		var cost float64
		if err := rows.Scan(&model, &cost); err != nil {
			t.Fatal(err)
		}
		got[model] = cost
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || math.Abs(got["claude-sonnet-5"]-0.0001) > 1e-9 {
		t.Fatalf("usage_daily buckets = %#v, want only claude-sonnet-5 holding the corrected cost", got)
	}
	var model string
	if err := db.QueryRow(`SELECT model FROM task_run_usage WHERE session_key='a'`).Scan(&model); err != nil {
		t.Fatal(err)
	}
	if model != "claude-sonnet-5" {
		t.Fatalf("stored model = %q, want claude-sonnet-5 until the next run", model)
	}
}

// A model id that sanitizing changes must keep its static price: pricing uses
// the raw id, and only the stored label is sanitized.
func TestTaskRunUsageSanitizedModelKeepsHubPricing(t *testing.T) {
	for _, model := range []string{"claude-sonnet-5-5[1m]", "claude-sonnet-5-5 (beta)", "anthropic/claude-sonnet-5-5" + strings.Repeat("x", 200)} {
		t.Run(model[:min(len(model), 40)], func(t *testing.T) {
			s, db, claw := newUsageTestServer(t)
			defer db.Close()
			snap := usageSnapshot("a", 1_000_000, 100_000, 1_100_000, model)
			snap.EstimatedCostUSD = ptr(0.0)
			if err := s.recordTaskRunUsage(claw, snap); err != nil {
				t.Fatal(err)
			}
			var cost float64
			var source, stored string
			if err := db.QueryRow(`SELECT estimated_cost_usd,cost_source,model FROM task_run_usage WHERE session_key='a'`).Scan(&cost, &source, &stored); err != nil {
				t.Fatal(err)
			}
			const want = 19.5 // same as TestTaskRunUsageZeroGatewayCostFallsBackToHubPricing
			if math.Abs(cost-want) > 1e-9 || source != "hub_pricing" {
				t.Fatalf("cost=%v source=%q, want %v hub_pricing", cost, source, want)
			}
			if stored != normalizeTaskRunUsageModel(model) {
				t.Fatalf("stored model = %q, want the sanitized %q", stored, normalizeTaskRunUsageModel(model))
			}
		})
	}
}

func TestTaskRunUsageZeroGatewayCostFallsBackToHubPricing(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	// OpenClaw reports $0 for models it cannot price.
	snap := usageSnapshot("a", 1_000_000, 100_000, 1_100_000, "anthropic/claude-sonnet-5-5")
	snap.EstimatedCostUSD = ptr(0.0)
	if err := s.recordTaskRunUsage(claw, snap); err != nil {
		t.Fatal(err)
	}
	var cost float64
	var source string
	if err := db.QueryRow(`SELECT estimated_cost_usd,cost_source FROM task_run_usage WHERE session_key='a'`).Scan(&cost, &source); err != nil {
		t.Fatal(err)
	}
	const want = 19.5 // $3 input/output plus estimated cache at the default 6.5x ratio.
	if math.Abs(cost-want) > 1e-9 || source != "hub_pricing" {
		t.Fatalf("cost=%v source=%q, want %v hub_pricing", cost, source, want)
	}
	// A repeated $0 heartbeat must not wipe the estimate.
	if err := s.recordTaskRunUsage(claw, snap); err != nil {
		t.Fatal(err)
	}
	var summaryCost float64
	if err := db.QueryRow(`SELECT estimated_cost_usd FROM task_run_summaries WHERE run_id='run-usage'`).Scan(&summaryCost); err != nil {
		t.Fatal(err)
	}
	if _, _, _, dailyCost := queryUsageDaily(t, db); math.Abs(summaryCost-want) > 1e-9 || math.Abs(dailyCost-want) > 1e-9 {
		t.Fatalf("summary=%v daily=%v, want %v", summaryCost, dailyCost, want)
	}
}

func TestTaskRunUsageUnknownModelGetsNoEstimatedCost(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	for _, model := range []string{"", "gpt-9-mega"} {
		if err := s.recordTaskRunUsage(claw, usageSnapshot("sess-"+model, 10, 5, 15, model)); err != nil {
			t.Fatal(err)
		}
	}
	var withCost int
	if err := db.QueryRow(`SELECT count(*) FROM task_run_usage WHERE estimated_cost_usd IS NOT NULL`).Scan(&withCost); err != nil {
		t.Fatal(err)
	}
	if withCost != 0 {
		t.Fatalf("unknown/missing models must not be priced, got %d costed rows", withCost)
	}
}

func TestHeartbeatIngestsTaskRunUsage(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{ClawToken: "claw-token"}, "", "", "")
	const clawID = "usage-heartbeat"
	conn := watchdogClaw(t, s, clawID)
	runID, _, err := s.ensureTaskRunForClaw(clawID, TaskRunStart{RunKind: taskRunKindPRTask, OwnerType: taskRunOwnerFactory, AnalyticsEnabled: true, Tags: []string{}})
	if err != nil {
		t.Fatalf("create task run: %v", err)
	}
	if err := wsjson.Write(context.Background(), conn, types.WSMessage{Type: "heartbeat", Payload: map[string]any{
		"gateway_healthy": true, "session_key": "sess-1",
		"input_tokens": 100, "output_tokens": 40, "total_tokens": 140,
		"estimated_cost_usd": 0.05, "model": "claude-sonnet-5", "model_provider": "anthropic",
	}}); err != nil {
		t.Fatal(err)
	}
	eventuallyWatchdog(t, func() bool {
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM task_run_usage WHERE run_id=? AND session_key='sess-1'`, runID).Scan(&n)
		return n == 1
	}, "usage row ingested from heartbeat")
	var in, out, total int
	var cost float64
	var model, provider, source string
	if err := db.QueryRow(`SELECT input_tokens,output_tokens,total_tokens,estimated_cost_usd,model,model_provider,cost_source FROM task_run_usage WHERE run_id=?`, runID).Scan(&in, &out, &total, &cost, &model, &provider, &source); err != nil {
		t.Fatal(err)
	}
	if in != 100 || out != 40 || total != 140 || cost != 0.05 || model != "claude-sonnet-5" || provider != "anthropic" || source != "gateway" {
		t.Fatalf("unexpected usage row: %d/%d/%d cost=%v model=%q provider=%q source=%q", in, out, total, cost, model, provider, source)
	}
	eventuallyWatchdog(t, func() bool {
		var sumTotal int
		_ = db.QueryRow(`SELECT total_tokens FROM task_run_summaries WHERE run_id=?`, runID).Scan(&sumTotal)
		return sumTotal == 140
	}, "summary usage columns updated")
}

func TestNormalizeTaskRunUsageProviderAndModel(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"   ", ""},
		{"anthropic", "anthropic"},
		{"OpenAI", "openai"},
		{" openai ", "openai"},
		{"azure-openai", "azure-openai"},
		{strings.Repeat("a", 32), strings.Repeat("a", 32)},
		{strings.Repeat("a", 33), "unknown"},
		{"-openai", "unknown"},
		{"open_ai", "unknown"},
		{"<script>", "unknown"},
		{"a b", "unknown"},
		{strings.Repeat("x", 10*1024), "unknown"},
		// The costs breakdown fold row is "other"; a VM must not forge it.
		{"other", "unknown"},
		{"Other", "unknown"},
		{" OTHER ", "unknown"},
		{"other-cloud", "other-cloud"},
	} {
		if got := normalizeTaskRunUsageProvider(tc.in); got != tc.want {
			t.Errorf("normalizeTaskRunUsageProvider(%.40q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"   ", ""},
		{"claude-sonnet-4-6", "claude-sonnet-4-6"},
		{"gpt-5.5", "gpt-5.5"},
		{"openai/gpt-5.5", "openai/gpt-5.5"},
		{"Claude-Opus:latest+v2", "Claude-Opus:latest+v2"},
		{strings.Repeat("m", 128), strings.Repeat("m", 128)},
		{strings.Repeat("m", 129), strings.Repeat("m", 128)},
		{"claude-opus-4-6[1m]", "claude-opus-4-6[1m]"},
		{"claude-sonnet-4-5@20250929", "claude-sonnet-4-5@20250929"},
		{"gpt 5", "gpt5"},
		{`gpt-"5"`, "gpt-5"},
		{"'gpt-5'", "gpt-5"},
		{"-gpt-5", "gpt-5"},
		{"<script>", "script"},
		{"\"'<> ", "unknown"},
		{"[@]-", "unknown"},
		{"other", "unknown"},
		{"OTHER", "unknown"},
		{"o t h e r", "unknown"},
		{"other-model", "other-model"},
	} {
		if got := normalizeTaskRunUsageModel(tc.in); got != tc.want {
			t.Errorf("normalizeTaskRunUsageModel(%.40q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRecordTaskRunUsageNormalizesForgedProviderAndModel(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{ClawToken: "claw-token"}, "", "", "")
	const clawID = "usage-forged"
	conn := watchdogClaw(t, s, clawID)
	runID, _, err := s.ensureTaskRunForClaw(clawID, TaskRunStart{RunKind: taskRunKindPRTask, OwnerType: taskRunOwnerFactory, AnalyticsEnabled: true, Tags: []string{}})
	if err != nil {
		t.Fatalf("create task run: %v", err)
	}
	cases := []struct {
		session, provider, model string
		wantProvider, wantModel  string
	}{
		{"upper", "OpenAI", "gpt-5.5", "openai", "gpt-5.5"},
		{"script", "<script>", "claude-sonnet-4-6", "unknown", "claude-sonnet-4-6"},
		{"space", "a b", "claude-sonnet-4-6", "unknown", "claude-sonnet-4-6"},
		{"huge", strings.Repeat("x", 10*1024), "claude-sonnet-4-6", "unknown", "claude-sonnet-4-6"},
		{"model-space", "anthropic", "claude sonnet", "anthropic", "claudesonnet"},
		{"model-quote", "anthropic", `claude"sonnet`, "anthropic", "claudesonnet"},
		{"model-long", "anthropic", strings.Repeat("m", 129), "anthropic", strings.Repeat("m", 128)},
		{"model-nothing-left", "anthropic", `"<>"`, "anthropic", "unknown"},
		{"forged-other", "OTHER", "Other", "unknown", "unknown"},
		// Not reported stays empty (contract change A5); the costs API maps it to unknown.
		{"empty", "", "", "", ""},
	}
	for _, tc := range cases {
		if err := wsjson.Write(context.Background(), conn, types.WSMessage{Type: "heartbeat", Payload: map[string]any{
			"gateway_healthy": true, "session_key": tc.session,
			"input_tokens": 10, "output_tokens": 5, "total_tokens": 15,
			"estimated_cost_usd": 0.01, "model": tc.model, "model_provider": tc.provider,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	eventuallyWatchdog(t, func() bool {
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM task_run_usage WHERE run_id=?`, runID).Scan(&n)
		return n == len(cases)
	}, "forged usage rows ingested from heartbeats")
	for _, tc := range cases {
		var provider, model string
		if err := db.QueryRow(`SELECT model_provider, model FROM task_run_usage WHERE run_id=? AND session_key=?`, runID, tc.session).Scan(&provider, &model); err != nil {
			t.Fatalf("%s: %v", tc.session, err)
		}
		if provider != tc.wantProvider || model != tc.wantModel {
			t.Errorf("%s: stored provider=%.40q model=%.40q, want %q/%q", tc.session, provider, model, tc.wantProvider, tc.wantModel)
		}
	}
}

// A VM forging thousands of distinct providers and models must not blow up the
// costs response: each breakdown list stays at 20 rows plus one "other" row.
func TestRecordTaskRunUsageForgedCardinalityKeepsCostsBreakdownBounded(t *testing.T) {
	s, db, _ := newUsageTestServer(t)
	defer db.Close()
	now := time.Now().UTC()
	if _, err := db.Exec(`UPDATE task_run_summaries SET started_at=? WHERE run_id='run-usage'`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Ingest normalization is covered through heartbeats above; seed the 5000
	// forged rows in one transaction through the same normalizers.
	const forged = 5000
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range forged {
		session := fmt.Sprintf("s-%04d", i)
		model, provider := normalizeTaskRunUsageModel(fmt.Sprintf("Model-%04d", i)), normalizeTaskRunUsageProvider(fmt.Sprintf("Forged-%04d", i))
		if _, err := tx.Exec(`INSERT INTO task_run_usage(id,tenant_id,run_id,session_key,model,model_provider,committed_total_tokens,committed_cost_usd,usage_day,first_seen_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			uuid.NewString(), "tenant", "run-usage", session, model, provider,
			2, float64(i+1)/1000, now.Format("2006-01-02"), now.UnixMilli(), now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if err := addTaskRunUsageModelDelta(tx, "tenant", "run-usage", session, provider, model, 0, 0, 2, float64(i+1)/1000, 0, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	response, err := s.readTaskRunAnalyticsCostsWithOptions(taskRunAnalyticsFilters{TenantID: "tenant"}, now, 30, "model", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(response.ByProvider) != 21 || len(response.ByModel) != 21 {
		t.Fatalf("breakdown lengths = %d/%d, want 20 rows plus other", len(response.ByProvider), len(response.ByModel))
	}
	if top := response.ByProvider[0]; top.Provider != "forged-4999" || top.RunCount != 1 {
		t.Fatalf("top provider = %+v, want lowercased forged-4999", top)
	}
	if top := response.ByModel[0]; top.Provider != "forged-4999" || top.Model != "Model-4999" {
		t.Fatalf("top model = %+v", top)
	}
	otherProvider, otherModel := response.ByProvider[20], response.ByModel[20]
	if otherProvider.Provider != "other" || otherProvider.RunCount != 1 || otherProvider.TotalTokens != 2*(forged-20) {
		t.Fatalf("other provider = %+v", otherProvider)
	}
	if otherModel.Provider != "other" || otherModel.Model != "other" || otherModel.RunCount != 1 || otherModel.TotalTokens != 2*(forged-20) {
		t.Fatalf("other model = %+v", otherModel)
	}
	var providerCost, modelCost float64
	for i := range response.ByProvider {
		providerCost += response.ByProvider[i].CostUsd
		modelCost += response.ByModel[i].CostUsd
	}
	wantCost := float64(forged*(forged+1)/2) / 1000
	if math.Abs(providerCost-wantCost) > 1e-6 || math.Abs(modelCost-wantCost) > 1e-6 {
		t.Fatalf("breakdown cost = %v/%v, want %v", providerCost, modelCost, wantCost)
	}
}

func TestMigrateBackfillsUsageDayFromUpdatedAt(t *testing.T) {
	s, db, _ := newUsageTestServer(t)
	defer db.Close()
	_ = s
	// Simulate a pre-migration row: usage_day was introduced with DEFAULT ''.
	updatedAt := time.Date(2026, 7, 10, 15, 30, 0, 0, time.UTC).UnixMilli()
	if _, err := db.Exec(`INSERT INTO task_run_usage(id,tenant_id,run_id,session_key,model,model_provider,input_tokens,output_tokens,total_tokens,committed_input_tokens,committed_output_tokens,committed_total_tokens,committed_cost_usd,estimated_cost_usd,cost_source,usage_day,first_seen_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		uuid.NewString(), "tenant", "run-usage", "sess-legacy", "claude-sonnet-5", "anthropic", 10, 5, 15, 10, 5, 15, 0.01, 0.01, "hub_pricing", "", updatedAt, updatedAt); err != nil {
		t.Fatal(err)
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	var day string
	if err := db.QueryRow(`SELECT usage_day FROM task_run_usage WHERE session_key='sess-legacy'`).Scan(&day); err != nil {
		t.Fatal(err)
	}
	if day != "2026-07-10" {
		t.Fatalf("usage_day = %q, want 2026-07-10", day)
	}
}

func TestMigrateBackfillsZeroGatewayUsageCost(t *testing.T) {
	_, db, _ := newUsageTestServer(t)
	defer db.Close()
	// Session with two $0 gateway runs (1M/100k committed, last run 500k/50k),
	// plus an unpriced model and a genuinely priced row that must stay as-is.
	insert := func(session, model string, in, out, comIn, comOut int, cost float64, source string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO task_run_usage(id,tenant_id,run_id,session_key,model,model_provider,input_tokens,output_tokens,total_tokens,committed_input_tokens,committed_output_tokens,committed_total_tokens,committed_cost_usd,estimated_cost_usd,cost_source,usage_day,first_seen_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			uuid.NewString(), "tenant", "run-usage", session, model, "anthropic", in, out, in+out, comIn, comOut, comIn+comOut, cost, cost, source, "2026-10-07", 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	insert("zero", "claude-sonnet-5-5", 500_000, 50_000, 1_000_000, 100_000, 0, "gateway")
	insert("unpriced", "gpt-9-mega", 10, 5, 10, 5, 0, "gateway")
	insert("real", "claude-sonnet-5", 10, 5, 10, 5, 0.5, "gateway")
	if _, err := db.Exec(`DELETE FROM hub_migrations WHERE name='zero_gateway_usage_cost_v1'`); err != nil {
		t.Fatal(err)
	}
	for range 2 { // second migrate must be a no-op
		if err := migrate(db); err != nil {
			t.Fatal(err)
		}
	}
	var last, committed float64
	var source string
	if err := db.QueryRow(`SELECT estimated_cost_usd,committed_cost_usd,cost_source FROM task_run_usage WHERE session_key='zero'`).Scan(&last, &committed, &source); err != nil {
		t.Fatal(err)
	}
	if math.Abs(last-1.5) > 1e-9 || math.Abs(committed-3.0) > 1e-9 || source != "hub_pricing" {
		t.Fatalf("zero row = %v/%v/%q, want 1.5/3/hub_pricing", last, committed, source)
	}
	var unpricedSource string
	if err := db.QueryRow(`SELECT cost_source FROM task_run_usage WHERE session_key='unpriced'`).Scan(&unpricedSource); err != nil {
		t.Fatal(err)
	}
	if unpricedSource != "gateway" {
		t.Fatalf("unpriced row source = %q, want gateway", unpricedSource)
	}
	var summary, daily float64
	if err := db.QueryRow(`SELECT estimated_cost_usd FROM task_run_summaries WHERE run_id='run-usage'`).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT cost_usd FROM usage_daily WHERE day='2026-10-07' AND model='claude-sonnet-5-5'`).Scan(&daily); err != nil {
		t.Fatal(err)
	}
	if math.Abs(summary-3.5) > 1e-9 || math.Abs(daily-3.0) > 1e-9 {
		t.Fatalf("summary=%v daily=%v, want 3.5 and 3", summary, daily)
	}
}

func TestTaskRunUsageZeroGatewayCostNeverOverridesKnownCost(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	cost := func(session string) (float64, string) {
		t.Helper()
		var c float64
		var src string
		if err := db.QueryRow(`SELECT estimated_cost_usd,cost_source FROM task_run_usage WHERE session_key=?`, session).Scan(&c, &src); err != nil {
			t.Fatal(err)
		}
		return c, src
	}
	// Real gateway cost followed by a $0 heartbeat keeps the real cost.
	real := usageSnapshot("real", 1_000_000, 100_000, 1, "claude-sonnet-5-5")
	real.EstimatedCostUSD = ptr(2.5)
	zero := real
	zero.EstimatedCostUSD = ptr(0.0)
	for _, snap := range []taskRunUsageSnapshot{real, zero} {
		if err := s.recordTaskRunUsage(claw, snap); err != nil {
			t.Fatal(err)
		}
	}
	if c, src := cost("real"); c != 2.5 || src != "gateway" {
		t.Fatalf("real then zero = %v/%q, want 2.5/gateway", c, src)
	}
	// A $0 run estimated by the hub is replaced by a later real gateway cost.
	est := usageSnapshot("est", 1_000_000, 100_000, 1, "claude-sonnet-5-5")
	est.EstimatedCostUSD = ptr(0.0)
	corrected := est
	corrected.EstimatedCostUSD = ptr(2.0)
	for _, snap := range []taskRunUsageSnapshot{est, corrected} {
		if err := s.recordTaskRunUsage(claw, snap); err != nil {
			t.Fatal(err)
		}
	}
	if c, src := cost("est"); c != 2.0 || src != "gateway" {
		t.Fatalf("zero then real = %v/%q, want 2/gateway", c, src)
	}
	var summary float64
	if err := db.QueryRow(`SELECT estimated_cost_usd FROM task_run_summaries WHERE run_id='run-usage'`).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if _, _, _, daily := queryUsageDaily(t, db); math.Abs(summary-4.5) > 1e-9 || math.Abs(daily-4.5) > 1e-9 {
		t.Fatalf("summary=%v daily=%v, want 4.5", summary, daily)
	}
}

func TestTaskRunUsagePricesCacheTokensWhenGatewayCannot(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	snap := func(session string, in, out, cacheRead, cacheWrite int, cost float64) taskRunUsageSnapshot {
		u := usageSnapshot(session, in, out, 1, "anthropic/claude-sonnet-5-5")
		u.EstimatedCostUSD = ptr(cost)
		u.CacheReadTokens, u.CacheWriteTokens = ptr(cacheRead), ptr(cacheWrite)
		return u
	}
	for _, u := range []taskRunUsageSnapshot{
		snap("a", 100_000, 10_000, 1_000_000, 100_000, 0),   // run 1: $0.20 + $0.10 + $0.20 + $0.25
		snap("a", 100_000, 10_000, 2_000_000, 100_000, 0),   // cache-only update: +$0.20
		snap("a", 200_000, 20_000, 2_000_000, 300_000, 0),   // run 2: $0.40 + $0.20 + $0.50
		snap("b", 100_000, 10_000, 9_000_000, 900_000, 1.5), // gateway priced: cache ignored
	} {
		if err := s.recordTaskRunUsage(claw, u); err != nil {
			t.Fatal(err)
		}
	}
	var committed float64
	var cacheRead, cacheWrite int
	if err := db.QueryRow(`SELECT committed_cost_usd,cache_read_tokens,cache_write_tokens FROM task_run_usage WHERE session_key='a'`).Scan(&committed, &cacheRead, &cacheWrite); err != nil {
		t.Fatal(err)
	}
	if math.Abs(committed-2.05) > 1e-9 || cacheRead != 2_000_000 || cacheWrite != 300_000 {
		t.Fatalf("session a = $%v cache %d/%d, want $2.05 cache 2000000/300000", committed, cacheRead, cacheWrite)
	}
	var summary float64
	if err := db.QueryRow(`SELECT estimated_cost_usd FROM task_run_summaries WHERE run_id='run-usage'`).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if _, _, _, daily := queryUsageDaily(t, db); math.Abs(summary-3.55) > 1e-9 || math.Abs(daily-3.55) > 1e-9 {
		t.Fatalf("summary=%v daily=%v, want 3.55", summary, daily)
	}
}

func TestTaskRunUsageCacheCostEdgeCases(t *testing.T) {
	committed := func(t *testing.T, db *sql.DB, session string) float64 {
		t.Helper()
		var c float64
		if err := db.QueryRow(`SELECT committed_cost_usd FROM task_run_usage WHERE session_key=?`, session).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	snap := func(in, out int, cost float64, cache *[2]int) taskRunUsageSnapshot {
		u := usageSnapshot("a", in, out, 1, "anthropic/claude-sonnet-5-5")
		u.EstimatedCostUSD = ptr(cost)
		if cache != nil {
			u.CacheReadTokens, u.CacheWriteTokens = ptr(cache[0]), ptr(cache[1])
		}
		return u
	}
	record := func(t *testing.T, s *Server, claw string, snaps ...taskRunUsageSnapshot) {
		t.Helper()
		for _, u := range snaps {
			if err := s.recordTaskRunUsage(claw, u); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("gateway correction replaces hub cache cost", func(t *testing.T) {
		s, db, claw := newUsageTestServer(t)
		defer db.Close()
		// Hub: $0.30 in/out + $0.45 cache; then the gateway prices the same run.
		record(t, s, claw, snap(100_000, 10_000, 0, &[2]int{1_000_000, 100_000}), snap(100_000, 10_000, 0.80, nil))
		if got := committed(t, db, "a"); math.Abs(got-0.80) > 1e-9 {
			t.Fatalf("committed = %v, want 0.80", got)
		}
	})
	t.Run("first cache counters on a gateway-priced session estimate the new run", func(t *testing.T) {
		s, db, claw := newUsageTestServer(t)
		defer db.Close()
		// Run A priced by the gateway ($1, cache included), then run B unpriced
		// with 2M cumulative cache reads. The hub cannot split them between A
		// and B, so B's cache is estimated (default 6.5x) and later counter
		// growth is charged exactly.
		record(t, s, claw, snap(100_000, 10_000, 1.0, nil), snap(200_000, 20_000, 0, &[2]int{2_000_000, 0}), snap(200_000, 20_000, 0, &[2]int{3_000_000, 0}))
		// $1 + $0.60 run B in/out + $3.30 estimated cache + 1M new reads ($0.20).
		if got := committed(t, db, "a"); math.Abs(got-5.10) > 1e-6 {
			t.Fatalf("committed = %v, want 5.10", got)
		}
		var approx bool
		if err := db.QueryRow(`SELECT cost_approximate FROM task_run_usage WHERE session_key='a'`).Scan(&approx); err != nil {
			t.Fatal(err)
		}
		if !approx {
			t.Fatal("baseline run with estimated cache must be approximate")
		}
	})
	t.Run("stale snapshot does not re-bill cache", func(t *testing.T) {
		s, db, claw := newUsageTestServer(t)
		defer db.Close()
		record(t, s, claw,
			snap(100_000, 10_000, 0, &[2]int{1_000_000, 0}),
			snap(100_000, 10_000, 0, &[2]int{2_000_000, 0}),
			snap(100_000, 10_000, 0, &[2]int{1_000_000, 0}), // out of order
			snap(100_000, 10_000, 0, &[2]int{2_000_000, 0}),
		)
		// $0.30 in/out + 2M cache reads ($0.40).
		if got := committed(t, db, "a"); math.Abs(got-0.70) > 1e-9 {
			t.Fatalf("committed = %v, want 0.70", got)
		}
	})
}

func TestMigrateScalesSonnet55CostWithoutCache(t *testing.T) {
	_, db, _ := newUsageTestServer(t)
	defer db.Close()
	insert := func(session, model string, cache any) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO task_run_usage(id,tenant_id,run_id,session_key,model,model_provider,input_tokens,output_tokens,total_tokens,committed_input_tokens,committed_output_tokens,committed_total_tokens,committed_cost_usd,estimated_cost_usd,cost_source,usage_day,cache_read_tokens,cache_write_tokens,first_seen_at,updated_at) VALUES(?,?,?,?,?,?,1,1,2,1,1,2,1.0,0.5,'hub_pricing','2026-10-08',?,?,0,0)`,
			uuid.NewString(), "tenant", "run-usage", session, model, "anthropic", cache, cache); err != nil {
			t.Fatal(err)
		}
	}
	insert("no-cache", "claude-sonnet-5-5", nil)
	insert("with-cache", "claude-sonnet-5-5", 100)
	insert("other-model", "gpt-5", nil)
	if _, err := db.Exec(`DELETE FROM hub_migrations WHERE name='sonnet55_cache_estimate_v1'`); err != nil {
		t.Fatal(err)
	}
	for range 2 { // second migrate must be a no-op
		if err := migrate(db); err != nil {
			t.Fatal(err)
		}
	}
	var committed, estimated float64
	var note string
	if err := db.QueryRow(`SELECT committed_cost_usd,estimated_cost_usd,cost_note FROM task_run_usage WHERE session_key='no-cache'`).Scan(&committed, &estimated, &note); err != nil {
		t.Fatal(err)
	}
	if math.Abs(committed-sonnet55CacheMultiplier) > 1e-9 || math.Abs(estimated-sonnet55CacheMultiplier/2) > 1e-9 || note != "cache_estimate_x20.2" {
		t.Fatalf("no-cache row = %v/%v/%q", committed, estimated, note)
	}
	for _, session := range []string{"with-cache", "other-model"} {
		if err := db.QueryRow(`SELECT committed_cost_usd,cost_note FROM task_run_usage WHERE session_key=?`, session).Scan(&committed, &note); err != nil {
			t.Fatal(err)
		}
		if committed != 1.0 || note != "" {
			t.Fatalf("%s row = %v/%q, want untouched", session, committed, note)
		}
	}
	var summary, daily float64
	if err := db.QueryRow(`SELECT estimated_cost_usd FROM task_run_summaries WHERE run_id='run-usage'`).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT cost_usd FROM usage_daily WHERE day='2026-10-08' AND model='claude-sonnet-5-5'`).Scan(&daily); err != nil {
		t.Fatal(err)
	}
	if math.Abs(summary-(sonnet55CacheMultiplier+2)) > 1e-9 || math.Abs(daily-(sonnet55CacheMultiplier-1)) > 1e-9 {
		t.Fatalf("summary=%v daily=%v", summary, daily)
	}
}

func TestMigrateRecalibratesSonnet55CacheEstimate(t *testing.T) {
	_, db, _ := newUsageTestServer(t)
	defer db.Close()
	// One row estimated at 20.2x by v1, one never estimated: a fresh pass of
	// v1 then v2 must land both on 6.5x.
	if _, err := db.Exec(`INSERT INTO task_run_usage(id,tenant_id,run_id,session_key,model,model_provider,input_tokens,output_tokens,total_tokens,committed_input_tokens,committed_output_tokens,committed_total_tokens,committed_cost_usd,estimated_cost_usd,cost_source,usage_day,cost_note,first_seen_at,updated_at) VALUES
		(?,'tenant','run-usage','v1','claude-sonnet-5-5','anthropic',1,1,2,1,1,2,20.2,10.1,'hub_pricing','2026-10-08','cache_estimate_x20.2',0,0),
		(?,'tenant','run-usage','fresh','claude-sonnet-5-5','anthropic',1,1,2,1,1,2,1.0,0.5,'hub_pricing','2026-10-08','',0,0)`, uuid.NewString(), uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO usage_daily(tenant_id,day,workspace_name,factory_name,workflow_name,model,cost_usd,updated_at) VALUES('tenant','2026-10-08','','','','claude-sonnet-5-5',21.2,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM hub_migrations WHERE name IN ('sonnet55_cache_estimate_v1','sonnet55_cache_estimate_v2')`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migrate(db); err != nil {
			t.Fatal(err)
		}
	}
	for _, session := range []string{"v1", "fresh"} {
		var committed, estimated float64
		var note string
		if err := db.QueryRow(`SELECT committed_cost_usd,estimated_cost_usd,cost_note FROM task_run_usage WHERE session_key=?`, session).Scan(&committed, &estimated, &note); err != nil {
			t.Fatal(err)
		}
		if math.Abs(committed-6.5) > 1e-9 || math.Abs(estimated-3.25) > 1e-9 || note != "cache_estimate_x6.5" {
			t.Fatalf("%s row = %v/%v/%q, want 6.5/3.25/cache_estimate_x6.5", session, committed, estimated, note)
		}
	}
	var summary, daily float64
	if err := db.QueryRow(`SELECT estimated_cost_usd FROM task_run_summaries WHERE run_id='run-usage'`).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT cost_usd FROM usage_daily WHERE day='2026-10-08' AND model='claude-sonnet-5-5'`).Scan(&daily); err != nil {
		t.Fatal(err)
	}
	if math.Abs(summary-13) > 1e-9 || math.Abs(daily-13) > 1e-9 {
		t.Fatalf("summary=%v daily=%v, want 13", summary, daily)
	}
}
