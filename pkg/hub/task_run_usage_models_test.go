package hub

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	"nhooyr.io/websocket/wsjson"
)

type usageTotals struct {
	in, out, total int64
	cost, approx   float64
}

func (u usageTotals) equal(o usageTotals) bool {
	return u.in == o.in && u.out == o.out && u.total == o.total && math.Abs(u.cost-o.cost) < 1e-9 && math.Abs(u.approx-o.approx) < 1e-9
}

func sumUsageByModel(t *testing.T, db *sql.DB, query string) map[string]usageTotals {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]usageTotals{}
	for rows.Next() {
		var key string
		var u usageTotals
		if err := rows.Scan(&key, &u.in, &u.out, &u.total, &u.cost, &u.approx); err != nil {
			t.Fatal(err)
		}
		out[key] = u
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func providerSnapshot(session string, in, out int, provider, model string, cost *float64) taskRunUsageSnapshot {
	snap := usageSnapshot(session, in, out, in+out, model)
	snap.ModelProvider = provider
	snap.EstimatedCostUSD = cost
	return snap
}

// T-B5.9: one session switching anthropic -> openai -> anthropic, then a
// cost-only correction. Each (provider, model) row holds exactly the deltas
// usage_daily received for that model, and together they equal the session's
// committed totals.
func TestTaskRunUsageModelsMatchUsageDaily(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	for _, snap := range []taskRunUsageSnapshot{
		// Hub-priced (no gateway cost), so a priced model also books an
		// approximate cache estimate.
		providerSnapshot("sess", 1000, 400, "anthropic", "claude-sonnet-4-6", nil),
		providerSnapshot("sess", 2000, 500, "openai", "gpt-5.5", ptr(0.03)),
		providerSnapshot("sess", 3000, 600, "anthropic", "claude-haiku-4-5", ptr(0.02)),
		// Same run, corrected cost, reported under another model: stays on haiku.
		providerSnapshot("sess", 3000, 600, "openai", "gpt-5.5", ptr(0.025)),
		// Repeated heartbeat: no deltas, no row change.
		providerSnapshot("sess", 3000, 600, "anthropic", "claude-haiku-4-5", ptr(0.025)),
	} {
		if err := s.recordTaskRunUsage(claw, snap); err != nil {
			t.Fatal(err)
		}
	}

	perModel := sumUsageByModel(t, db, `SELECT model_provider||'/'||model, input_tokens, output_tokens, total_tokens, cost_usd, approx_cost_usd FROM task_run_usage_models WHERE tenant_id='tenant' AND run_id='run-usage' AND session_key='sess'`)
	if len(perModel) != 3 {
		t.Fatalf("per-model rows = %+v, want sonnet, gpt-5.5 and haiku", perModel)
	}
	daily := sumUsageByModel(t, db, `SELECT model, SUM(input_tokens), SUM(output_tokens), SUM(total_tokens), SUM(cost_usd), SUM(approx_cost_usd) FROM usage_daily WHERE tenant_id='tenant' GROUP BY model`)
	for key, model := range map[string]string{
		"anthropic/claude-sonnet-4-6": "claude-sonnet-4-6",
		"openai/gpt-5.5":              "gpt-5.5",
		"anthropic/claude-haiku-4-5":  "claude-haiku-4-5",
	} {
		got, ok := perModel[key]
		if !ok || !got.equal(daily[model]) {
			t.Errorf("%s per-model = %+v (present=%v), usage_daily %s = %+v", key, got, ok, model, daily[model])
		}
	}
	if got := perModel["openai/gpt-5.5"]; got.in != 2000 || got.out != 500 || math.Abs(got.cost-0.03) > 1e-9 {
		t.Errorf("gpt-5.5 row = %+v, want 2000/500 at $0.03", got)
	}
	if got := perModel["anthropic/claude-haiku-4-5"]; got.in != 3000 || got.out != 600 || math.Abs(got.cost-0.025) > 1e-9 {
		t.Errorf("haiku row = %+v, want 3000/600 with the corrected $0.025", got)
	}
	if got := perModel["anthropic/claude-sonnet-4-6"]; got.in != 1000 || got.out != 400 {
		t.Errorf("sonnet row = %+v, want 1000/400", got)
	}

	var session usageTotals
	if err := db.QueryRow(`SELECT committed_input_tokens, committed_output_tokens, committed_total_tokens, committed_cost_usd FROM task_run_usage WHERE session_key='sess'`).Scan(&session.in, &session.out, &session.total, &session.cost); err != nil {
		t.Fatal(err)
	}
	var sum usageTotals
	for _, u := range perModel {
		sum.in, sum.out, sum.total, sum.cost = sum.in+u.in, sum.out+u.out, sum.total+u.total, sum.cost+u.cost
	}
	session.approx = sum.approx
	if !sum.equal(session) {
		t.Fatalf("per-model total %+v != session committed %+v", sum, session)
	}
}

// T-B5.9: the per-model delta is part of the ledger transaction: when it
// cannot be written, neither the session row nor usage_daily moves.
func TestTaskRunUsageModelsShareTheLedgerTransaction(t *testing.T) {
	s, db, claw := newUsageTestServer(t)
	defer db.Close()
	if err := s.recordTaskRunUsage(claw, providerSnapshot("sess", 100, 40, "anthropic", "claude-sonnet-4-6", ptr(0.01))); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER fail_usage_models BEFORE INSERT ON task_run_usage_models BEGIN SELECT RAISE(ABORT, 'usage models unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	err := s.recordTaskRunUsage(claw, providerSnapshot("sess", 200, 50, "openai", "gpt-5.5", ptr(0.02)))
	if err == nil || !strings.Contains(err.Error(), "usage models unavailable") {
		t.Fatalf("recordTaskRunUsage error = %v, want the per-model write failure", err)
	}
	in, out, _, cost := queryUsageDaily(t, db)
	if in != 100 || out != 40 || math.Abs(cost-0.01) > 1e-9 {
		t.Fatalf("usage_daily = %d/%d $%v after a failed per-model write, want the first run only", in, out, cost)
	}
	var committedIn int
	var model string
	if err := db.QueryRow(`SELECT committed_input_tokens, model FROM task_run_usage WHERE session_key='sess'`).Scan(&committedIn, &model); err != nil {
		t.Fatal(err)
	}
	if committedIn != 100 || model != "claude-sonnet-4-6" {
		t.Fatalf("session row = %d tokens on %q after a failed per-model write, want 100 on claude-sonnet-4-6", committedIn, model)
	}
}

// T-B5.9 over the wire: heartbeats on one session that switch providers land
// in one per-model row each.
func TestHeartbeatIngestsTaskRunUsageModels(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{ClawToken: "claw-token"}, "", "", "")
	const clawID = "usage-models-heartbeat"
	conn := watchdogClaw(t, s, clawID)
	runID, _, err := s.ensureTaskRunForClaw(clawID, TaskRunStart{RunKind: taskRunKindPRTask, OwnerType: taskRunOwnerFactory, AnalyticsEnabled: true, Tags: []string{}})
	if err != nil {
		t.Fatalf("create task run: %v", err)
	}
	for _, hb := range []map[string]any{
		{"input_tokens": 100, "output_tokens": 40, "total_tokens": 140, "estimated_cost_usd": 0.05, "model": "claude-sonnet-4-6", "model_provider": "anthropic"},
		{"input_tokens": 300, "output_tokens": 60, "total_tokens": 360, "estimated_cost_usd": 0.07, "model": "gpt-5.5", "model_provider": "OpenAI"},
	} {
		hb["gateway_healthy"], hb["session_key"] = true, "sess-1"
		if err := wsjson.Write(context.Background(), conn, types.WSMessage{Type: "heartbeat", Payload: hb}); err != nil {
			t.Fatal(err)
		}
	}
	eventuallyWatchdog(t, func() bool {
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM task_run_usage_models WHERE run_id=? AND session_key='sess-1'`, runID).Scan(&n)
		return n == 2
	}, "per-model rows ingested from heartbeats")
	got := sumUsageByModel(t, db, `SELECT model_provider||'/'||model, input_tokens, output_tokens, total_tokens, cost_usd, approx_cost_usd FROM task_run_usage_models WHERE session_key='sess-1'`)
	if a := got["anthropic/claude-sonnet-4-6"]; a.in != 100 || a.out != 40 || math.Abs(a.cost-0.05) > 1e-9 {
		t.Errorf("anthropic row = %+v, want 100/40 at $0.05", a)
	}
	if o := got["openai/gpt-5.5"]; o.in != 300 || o.out != 60 || math.Abs(o.cost-0.07) > 1e-9 {
		t.Errorf("openai row = %+v (provider normalized to lowercase), want 300/60 at $0.07", o)
	}
}
