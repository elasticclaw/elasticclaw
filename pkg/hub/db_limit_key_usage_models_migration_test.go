package hub

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// T-B5 (B5.1, NFR2): an existing hub database predates claws.limit_key. The
// column is added, every existing claw reads NULL (its llm_key is its limit
// key, as before) and the latch still finds it by llm_key.
func TestEffectiveLimitKeyColumnMigratesNullForExistingClaws(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "hub.db")+"?_time_format=sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE claws (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		name TEXT NOT NULL,
		template TEXT NOT NULL DEFAULT '',
		provider TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'offline',
		llm_key TEXT,
		created_at DATETIME NOT NULL
	)`); err != nil {
		t.Fatalf("create old claws table: %v", err)
	}
	for id, key := range map[string]any{"old-anthropic": "anthropic-main", "old-openai": "openai-main", "old-default": nil} {
		if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,provider,status,llm_key,created_at) VALUES(?,?,?,?,?,?,?)`,
			id, "tenant", "Claw "+id, "docker", "connected", key, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 {
		if err := migrate(db); err != nil {
			t.Fatalf("migrate #%d: %v", i+1, err)
		}
	}
	var columns int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('claws') WHERE name='limit_key'`).Scan(&columns); err != nil {
		t.Fatal(err)
	}
	if columns != 1 {
		t.Fatalf("claws.limit_key columns = %d, want 1", columns)
	}
	var withKey int
	if err := db.QueryRow(`SELECT COUNT(*) FROM claws WHERE limit_key IS NOT NULL`).Scan(&withKey); err != nil {
		t.Fatal(err)
	}
	if withKey != 0 {
		t.Fatalf("%d existing claws got a limit_key, want all NULL (no backfill)", withKey)
	}
	s := &Server{db: db}
	for key, want := range map[string]string{"anthropic-main": "old-anthropic", "openai-main": "old-openai", "": "old-default"} {
		if got := s.clawsForLLMKey(key); len(got) != 1 || got[0] != want {
			t.Errorf("clawsForLLMKey(%q) = %v, want [%s]", key, got, want)
		}
	}
}

type usageModelRow struct {
	in, out, total int64
	cost, approx   float64
}

func readUsageModelRows(t *testing.T, db *sql.DB) map[[3]string]usageModelRow {
	t.Helper()
	rows, err := db.Query(`SELECT session_key, model_provider, model, input_tokens, output_tokens, total_tokens, cost_usd, approx_cost_usd FROM task_run_usage_models WHERE tenant_id='tenant' AND run_id='run-usage'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[[3]string]usageModelRow{}
	for rows.Next() {
		var key [3]string
		var r usageModelRow
		if err := rows.Scan(&key[0], &key[1], &key[2], &r.in, &r.out, &r.total, &r.cost, &r.approx); err != nil {
			t.Fatal(err)
		}
		out[key] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// T-B5.8: sessions recorded before task_run_usage_models get one per-model row
// with their committed counters; the backfill runs once and the rows cascade
// with their session.
func TestMigrateAddsTaskRunUsageModelsWithBackfill(t *testing.T) {
	_, db, _ := newUsageTestServer(t)
	defer db.Close()
	// The schema before Stage B: no per-model table, no backfill marker.
	if _, err := db.Exec(`DROP TABLE task_run_usage_models`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM hub_migrations WHERE name='task_run_usage_models_v1'`); err != nil {
		t.Fatal(err)
	}
	insert := func(id, session, provider, model string, in, out, total int64, cost float64, approximate int) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO task_run_usage(id,tenant_id,run_id,session_key,model,model_provider,input_tokens,output_tokens,total_tokens,committed_input_tokens,committed_output_tokens,committed_total_tokens,committed_cost_usd,cost_approximate,usage_day,first_seen_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, "tenant", "run-usage", session, model, provider, in/2, out/2, total/2, in, out, total, cost, approximate, "2026-10-08", 1, 2); err != nil {
			t.Fatal(err)
		}
	}
	insert("sonnet", "s-sonnet", "anthropic", "claude-sonnet-4-6", 1000, 200, 1200, 0.5, 0)
	insert("gpt", "s-gpt", "openai", "gpt-5.5", 300, 100, 400, 0.2, 1)
	insert("unreported", "s-unreported", "", "", 10, 5, 15, 0, 0)

	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	want := map[[3]string]usageModelRow{
		{"s-sonnet", "anthropic", "claude-sonnet-4-6"}: {1000, 200, 1200, 0.5, 0},
		{"s-gpt", "openai", "gpt-5.5"}:                 {300, 100, 400, 0.2, 0.2},
		{"s-unreported", "", ""}:                       {10, 5, 15, 0, 0},
	}
	got := readUsageModelRows(t, db)
	if len(got) != len(want) {
		t.Fatalf("backfilled rows = %+v, want %+v", got, want)
	}
	for key, w := range want {
		g, ok := got[key]
		if !ok || g.in != w.in || g.out != w.out || g.total != w.total || math.Abs(g.cost-w.cost) > 1e-12 || math.Abs(g.approx-w.approx) > 1e-12 {
			t.Fatalf("backfilled %v = %+v (present=%v), want %+v", key, g, ok, w)
		}
	}
	var sessionIn, sessionOut, sessionTotal, modelIn, modelOut, modelTotal int64
	var sessionCost, modelCost float64
	if err := db.QueryRow(`SELECT SUM(committed_input_tokens),SUM(committed_output_tokens),SUM(committed_total_tokens),SUM(committed_cost_usd) FROM task_run_usage`).Scan(&sessionIn, &sessionOut, &sessionTotal, &sessionCost); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT SUM(input_tokens),SUM(output_tokens),SUM(total_tokens),SUM(cost_usd) FROM task_run_usage_models`).Scan(&modelIn, &modelOut, &modelTotal, &modelCost); err != nil {
		t.Fatal(err)
	}
	if sessionIn != modelIn || sessionOut != modelOut || sessionTotal != modelTotal || math.Abs(sessionCost-modelCost) > 1e-12 {
		t.Fatalf("per-model sums %d/%d/%d/$%v != committed session sums %d/%d/%d/$%v", modelIn, modelOut, modelTotal, modelCost, sessionIn, sessionOut, sessionTotal, sessionCost)
	}

	// A session recorded after the backfill is not backfilled again on the
	// next start: its per-model rows come from recordTaskRunUsage only.
	insert("late", "s-late", "openai", "gpt-5.5", 7, 7, 14, 0.1, 0)
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	if again := readUsageModelRows(t, db); len(again) != len(want) {
		t.Fatalf("rerun of the migration changed the per-model rows: %+v", again)
	}

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM task_run_usage WHERE id='sonnet'`); err != nil {
		t.Fatal(err)
	}
	var orphans int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_run_usage_models WHERE session_key='s-sonnet'`).Scan(&orphans); err != nil {
		t.Fatal(err)
	}
	if orphans != 0 {
		t.Fatalf("%d per-model rows survived their deleted session", orphans)
	}
}
