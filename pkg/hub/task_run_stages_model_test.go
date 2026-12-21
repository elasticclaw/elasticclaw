package hub

import (
	"database/sql"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

const (
	tsmDefaultModel = "anthropic/claude-sonnet-4-6"
	tsmOpusModel    = "anthropic/claude-opus-4-6"
	tsmHaikuModel   = "anthropic/claude-haiku-4-5"
	tsmOpenAIModel  = "openai/gpt-5.5"
)

// tsmModelEvent writes one model_selected event with the writer's detail keys
// (recordModelSelected) at a fixed time and returns its event key. key ""
// picks a random one.
func tsmModelEvent(t *testing.T, db *sql.DB, runID string, at int64, key, origin, stageID, applied, status, reason string) string {
	t.Helper()
	if key == "" {
		key = taskRunEventModelSelected + ":" + uuid.NewString()
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback()
	if err := recordTaskRunEventTx(tx, TaskRunEvent{
		RunID:     runID,
		EventKey:  key,
		EventType: taskRunEventModelSelected,
		EventTime: time.UnixMilli(at),
		Detail: map[string]any{
			"origin":          origin,
			"stage_id":        stageID,
			"requested_model": applied,
			"previous_model":  stageModelDefault,
			"applied_model":   applied,
			"generation":      at,
			"status":          status,
			"fallback_reason": reason,
			"error":           "",
		},
	}); err != nil {
		t.Fatalf("record model_selected at %d: %v", at, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return key
}

func tsmInsertStageRow(t *testing.T, db *sql.DB, tenantID, runID string, seq int64, stageID string, enteredAt int64, exitedAt any) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO task_run_stages(tenant_id, run_id, seq, stage_id, label, entered_at, exited_at, source) VALUES(?,?,?,?,?,?,?,?)`,
		tenantID, runID, seq, stageID, stageID, enteredAt, exitedAt, "backfill_messages"); err != nil {
		t.Fatalf("insert stage %s: %v", stageID, err)
	}
}

type tsmStageModel struct{ StageID, Model, Status, Reason string }

func tsmAssertStageModels(t *testing.T, stages []taskRunStage, want []tsmStageModel) {
	t.Helper()
	if len(stages) != len(want) {
		t.Fatalf("stage count = %d, want %d: %+v", len(stages), len(want), stages)
	}
	for i, w := range want {
		got := tsmStageModel{stages[i].StageID, stages[i].Model, stages[i].ModelStatus, stages[i].FallbackReason}
		if got != w {
			t.Errorf("stage %d = %+v, want %+v", i, got, w)
		}
	}
}

func tsmOpenDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// T-B6.1: each v1 stage carries the model of the model_selected events inside
// its window [entry, exit); a fallback of any origin marks the stage for the
// rest of the window; events outside every window or of another stage's
// switch change nothing; a stage without events has no model fields.
func TestTaskRunStagesCarryModelFromEvents(t *testing.T) {
	db := tsmOpenDB(t)
	const run = "run-tsm-windows"
	insertValidRun(t, db, run, 100)
	for i, stage := range []string{"plan", "implement", "review", "qa", "deploy"} {
		recordStage(t, db, "tenant", run, stage, stage, int64(i+1)*1000, "live")
	}

	// Before the first stage: a register fallback belongs to no stage.
	tsmModelEvent(t, db, run, 500, "", stageModelOriginRegister, "", stageModelDefault, stageModelStatusFallback, "claw_unreachable")
	// plan: its own switch; a successful re-apply and an undecodable event do
	// not change it; another event type with a fallback-shaped detail neither.
	tsmModelEvent(t, db, run, 1000, "", stageModelOriginStage, "plan", tsmOpusModel, stageModelStatusApplied, "")
	broken := tsmModelEvent(t, db, run, 1200, "", stageModelOriginTurn, "plan", stageModelDefault, stageModelStatusFallback, "unknown_model")
	if _, err := db.Exec(`UPDATE task_run_events SET detail='{"origin":"turn","status":5,"applied_model":"default"}' WHERE event_key=?`, broken); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := recordTaskRunEventTx(tx, TaskRunEvent{RunID: run, EventKey: "tsm-other-type", EventType: taskRunEventTaskStart, EventTime: time.UnixMilli(1300),
		Detail: map[string]any{"origin": "turn", "applied_model": "default", "status": "fallback", "fallback_reason": "unknown_model"}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tsmModelEvent(t, db, run, 1500, "", stageModelOriginReapply, "plan", tsmOpusModel, stageModelStatusReapplied, "")
	// implement: switched, then a later turn fallback; the marker survives a
	// later stage-origin event and a register re-send in the same window.
	tsmModelEvent(t, db, run, 2000, "", stageModelOriginStage, "implement", tsmOpenAIModel, stageModelStatusApplied, "")
	tsmModelEvent(t, db, run, 2400, "", stageModelOriginTurn, "implement", stageModelDefault, stageModelStatusFallback, "unknown_model")
	tsmModelEvent(t, db, run, 2600, "", stageModelOriginStage, "implement", tsmOpenAIModel, stageModelStatusApplied, "")
	tsmModelEvent(t, db, run, 2700, "", stageModelOriginRegister, "implement", stageModelDefault, stageModelStatusResent, "")
	// review: a stage without a model resets to the default (P5), then a
	// re-apply fallback on its last millisecond.
	tsmModelEvent(t, db, run, 3000, "", stageModelOriginStage, "review", stageModelDefault, stageModelStatusApplied, "")
	tsmModelEvent(t, db, run, 3999, "", stageModelOriginReapply, "review", stageModelDefault, stageModelStatusFallback, "model_not_found")
	// qa: only a late event of review's switch, which is not qa's.
	tsmModelEvent(t, db, run, 4500, "", stageModelOriginStage, "review", tsmHaikuModel, stageModelStatusApplied, "")
	// deploy (open): a fallback exactly on its entry, which is qa's exit.
	tsmModelEvent(t, db, run, 5000, "", stageModelOriginTurn, "deploy", stageModelDefault, stageModelStatusFallback, "provider_limited")

	stages, err := taskRunStagesForRun(db, "tenant", run)
	if err != nil {
		t.Fatalf("list stages: %v", err)
	}
	tsmAssertStageModels(t, stages, []tsmStageModel{
		{"plan", tsmOpusModel, stageModelStatusApplied, ""},
		{"implement", stageModelDefault, stageModelStatusFallback, "unknown_model"},
		{"review", stageModelDefault, stageModelStatusFallback, "model_not_found"},
		{"qa", "", "", ""},
		{"deploy", stageModelDefault, stageModelStatusFallback, "provider_limited"},
	})
}

// A stage with no exit time ends at the next stage's entry; an event in a gap
// between an exit and the next entry belongs to no stage.
func TestTaskRunStagesModelWindowEndsAtNextEntryAndSkipsGaps(t *testing.T) {
	db := tsmOpenDB(t)
	const run = "run-tsm-gaps"
	insertValidRun(t, db, run, 100)
	tsmInsertStageRow(t, db, "tenant", run, 1, "plan", 1000, nil)
	tsmInsertStageRow(t, db, "tenant", run, 2, "implement", 3000, int64(4000))
	tsmInsertStageRow(t, db, "tenant", run, 3, "review", 4500, nil)

	tsmModelEvent(t, db, run, 1000, "", stageModelOriginStage, "plan", tsmOpusModel, stageModelStatusApplied, "")
	tsmModelEvent(t, db, run, 2999, "", stageModelOriginTurn, "plan", stageModelDefault, stageModelStatusFallback, "unknown_model")
	tsmModelEvent(t, db, run, 3000, "", stageModelOriginStage, "implement", tsmOpenAIModel, stageModelStatusApplied, "")
	tsmModelEvent(t, db, run, 4200, "", stageModelOriginTurn, "implement", stageModelDefault, stageModelStatusFallback, "unknown_model")

	stages, err := taskRunStagesForRun(db, "tenant", run)
	if err != nil {
		t.Fatalf("list stages: %v", err)
	}
	tsmAssertStageModels(t, stages, []tsmStageModel{
		{"plan", stageModelDefault, stageModelStatusFallback, "unknown_model"},
		{"implement", tsmOpenAIModel, stageModelStatusApplied, ""},
		{"review", "", "", ""},
	})
}

// Events of the same millisecond apply in insertion order, not in event key
// order (keys hold random uuids).
func TestTaskRunStagesModelSameMillisecondUsesInsertionOrder(t *testing.T) {
	db := tsmOpenDB(t)
	const run = "run-tsm-tie"
	insertValidRun(t, db, run, 100)
	recordStage(t, db, "tenant", run, "plan", "plan", 1000, "live")
	tsmModelEvent(t, db, run, 1500, "model_selected:z-first", stageModelOriginStage, "plan", tsmOpenAIModel, stageModelStatusPending, "")
	tsmModelEvent(t, db, run, 1500, "model_selected:a-second", stageModelOriginStage, "plan", tsmOpenAIModel, stageModelStatusApplied, "")

	stages, err := taskRunStagesForRun(db, "tenant", run)
	if err != nil {
		t.Fatalf("list stages: %v", err)
	}
	tsmAssertStageModels(t, stages, []tsmStageModel{{"plan", tsmOpenAIModel, stageModelStatusApplied, ""}})
}

type tsmRunDetail struct {
	Stages []map[string]any `json:"stages"`
}

func tsmGetRunDetail(t *testing.T, s *Server, runID string) []map[string]any {
	t.Helper()
	var detail tsmRunDetail
	decodeTaskRunAnalyticsAPI(t, requestTaskRunAnalyticsAPI(t, s, http.MethodGet, "/api/analytics/runs/"+runID, "test-token"), &detail)
	return detail.Stages
}

// tsmStageFields returns the model fields of a stage view; absent keys are
// reported as "<absent>".
func tsmStageFields(stage map[string]any) tsmStageModel {
	field := func(key string) string {
		v, ok := stage[key]
		if !ok {
			return "<absent>"
		}
		return fmt.Sprint(v)
	}
	return tsmStageModel{field("stageId"), field("model"), field("modelStatus"), field("fallbackReason")}
}

func tsmAssertDetailStages(t *testing.T, stages []map[string]any, want []tsmStageModel) {
	t.Helper()
	if len(stages) != len(want) {
		t.Fatalf("stage count = %d, want %d: %v", len(stages), len(want), stages)
	}
	for i, w := range want {
		if got := tsmStageFields(stages[i]); got != w {
			t.Errorf("stage %d = %+v, want %+v", i, got, w)
		}
	}
}

func tsmSetConn(t *testing.T, s *Server, clawID, heartbeatModel string) {
	t.Helper()
	s.mu.Lock()
	s.claws[clawID] = &clawConn{id: clawID, tenantID: "test-tenant-id", heartbeatModel: heartbeatModel}
	s.mu.Unlock()
	t.Cleanup(func() {
		s.mu.Lock()
		delete(s.claws, clawID)
		s.mu.Unlock()
	})
}

// T-B6.1 at the run-detail endpoint: the stored "default" of a stage view is
// resolved to the heartbeat model while the session is on the default, else
// to claws.default_model; an explicit stage model is never rewritten; a
// stage without events carries no model keys; unresolvable stays "default".
func TestTaskRunAnalyticsRunDetailResolvesStageDefaultModel(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	const run, claw = "run-tsm-detail", "claw-tsm-detail"
	ts := int64(1760000000000)
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{
		RunID: run, AttemptID: "attempt-tsm-detail", ClawID: claw, TenantID: "test-tenant-id",
		OwnerType: taskRunOwnerFactory, Workspace: "eng", Factory: "bugfix", Integration: "github", Repo: "elastic/claw", StartedAt: ts,
	})
	for i, stage := range []string{"explicit", "reset", "fell", "none"} {
		recordStage(t, db, "test-tenant-id", run, stage, stage, ts+int64(i+1)*1000, "live")
	}
	tsmModelEvent(t, db, run, ts+1000, "", stageModelOriginStage, "explicit", tsmOpenAIModel, stageModelStatusApplied, "")
	tsmModelEvent(t, db, run, ts+2000, "", stageModelOriginStage, "reset", stageModelDefault, stageModelStatusApplied, "")
	tsmModelEvent(t, db, run, ts+3000, "", stageModelOriginStage, "fell", tsmOpusModel, stageModelStatusApplied, "")
	tsmModelEvent(t, db, run, ts+3500, "", stageModelOriginTurn, "fell", stageModelDefault, stageModelStatusFallback, "unknown_model")
	if _, err := db.Exec(`INSERT INTO claws(id, tenant_id, name, status, default_model, applied_model, tags, created_at) VALUES(?,?,?,?,?,?,?,datetime('now'))`,
		claw, "test-tenant-id", claw, "offline", tsmDefaultModel, stageModelDefault, "[]"); err != nil {
		t.Fatalf("insert claw: %v", err)
	}
	setClaw := func(t *testing.T, applied, defaultModel string) {
		t.Helper()
		if _, err := db.Exec(`UPDATE claws SET applied_model=?, default_model=? WHERE id=?`, applied, defaultModel, claw); err != nil {
			t.Fatal(err)
		}
	}
	want := func(def string) []tsmStageModel {
		return []tsmStageModel{
			{"explicit", tsmOpenAIModel, stageModelStatusApplied, "<absent>"},
			{"reset", def, stageModelStatusApplied, "<absent>"},
			{"fell", def, stageModelStatusFallback, "unknown_model"},
			{"none", "<absent>", "<absent>", "<absent>"},
		}
	}

	t.Run("offline claw resolves to its default_model", func(t *testing.T) {
		setClaw(t, stageModelDefault, tsmDefaultModel)
		tsmAssertDetailStages(t, tsmGetRunDetail(t, s, run), want(tsmDefaultModel))
	})
	t.Run("connected session on the default resolves to the heartbeat model", func(t *testing.T) {
		setClaw(t, "", tsmDefaultModel)
		tsmSetConn(t, s, claw, tsmHaikuModel)
		tsmAssertDetailStages(t, tsmGetRunDetail(t, s, run), want(tsmHaikuModel))
	})
	t.Run("connected session on a stage model resolves to default_model, not the heartbeat", func(t *testing.T) {
		setClaw(t, tsmOpenAIModel, tsmDefaultModel)
		tsmSetConn(t, s, claw, tsmOpenAIModel)
		tsmAssertDetailStages(t, tsmGetRunDetail(t, s, run), want(tsmDefaultModel))
	})
	t.Run("connected before any heartbeat model resolves to default_model", func(t *testing.T) {
		setClaw(t, stageModelDefault, tsmDefaultModel)
		tsmSetConn(t, s, claw, "")
		tsmAssertDetailStages(t, tsmGetRunDetail(t, s, run), want(tsmDefaultModel))
	})
	t.Run("nothing to resolve to keeps default", func(t *testing.T) {
		setClaw(t, "", "")
		tsmAssertDetailStages(t, tsmGetRunDetail(t, s, run), want(stageModelDefault))
	})
	t.Run("deleted claw row keeps default", func(t *testing.T) {
		if _, err := db.Exec(`DELETE FROM claws WHERE id=?`, claw); err != nil {
			t.Fatal(err)
		}
		tsmAssertDetailStages(t, tsmGetRunDetail(t, s, run), want(stageModelDefault))
	})
}

// T-B6.2: the run's events endpoint lists every model_selected row with its
// detail in time order. A run without stage rows (v2) has its switches only
// there; a v1 run's stage view reads the same rows the live writer stores.
func TestRunDetailEventsExposeModelSelected(t *testing.T) {
	s, db := newTaskRunAnalyticsAPITestServer(t)
	newClawRun := func(t *testing.T, id string) string {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO claws(id, tenant_id, name, status, default_model, tags, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
			id, "test-tenant-id", id, "offline", tsmDefaultModel, "[]"); err != nil {
			t.Fatalf("insert claw %s: %v", id, err)
		}
		runID, _, err := s.ensureTaskRunForClaw(id, TaskRunStart{RunKind: taskRunKindPRTask, OwnerType: taskRunOwnerFactory, AnalyticsEnabled: true, RequiresPR: true})
		if err != nil {
			t.Fatalf("ensure task run for %s: %v", id, err)
		}
		return runID
	}
	// Events and stage entries take now() in milliseconds; a pause keeps
	// their order unambiguous.
	tick := func() { time.Sleep(3 * time.Millisecond) }

	t.Run("v2 run without stages", func(t *testing.T) {
		const claw = "claw-tsm-v2"
		runID := newClawRun(t, claw)
		s.recordModelSelected(claw, modelSelectedEvent{Origin: stageModelOriginStage, StageID: "plan", Requested: tsmOpenAIModel, Applied: tsmOpenAIModel, Generation: 10, Status: stageModelStatusApplied})
		tick()
		s.recordModelSelected(claw, modelSelectedEvent{Origin: stageModelOriginTurn, StageID: "plan", Requested: tsmOpenAIModel, Previous: tsmOpenAIModel, Generation: 11, Status: stageModelStatusFallback, FallbackReason: "unknown_model", ErrorClass: "unknown_model"})
		tick()
		s.recordModelSelected(claw, modelSelectedEvent{Origin: stageModelOriginStage, StageID: "review", Requested: "", Previous: "", Generation: 12, Status: stageModelStatusUnchanged})

		var events taskRunAnalyticsEventsResponse
		decodeTaskRunAnalyticsAPI(t, requestTaskRunAnalyticsAPI(t, s, http.MethodGet, "/api/analytics/runs/"+runID+"/events", "test-token"), &events)
		type row struct{ Origin, Stage, Requested, Applied, Status, Reason string }
		var got []row
		var lastTime int64
		for _, ev := range events.Events {
			if ev.EventType != taskRunEventModelSelected {
				continue
			}
			if ev.EventTime < lastTime {
				t.Errorf("model_selected events out of time order: %d after %d", ev.EventTime, lastTime)
			}
			lastTime = ev.EventTime
			if _, ok := ev.Detail["generation"].(float64); !ok {
				t.Errorf("event detail generation = %#v, want a number", ev.Detail["generation"])
			}
			s := func(k string) string { v, _ := ev.Detail[k].(string); return v }
			got = append(got, row{s("origin"), s("stage_id"), s("requested_model"), s("applied_model"), s("status"), s("fallback_reason")})
		}
		want := []row{
			{stageModelOriginStage, "plan", tsmOpenAIModel, tsmOpenAIModel, stageModelStatusApplied, ""},
			{stageModelOriginTurn, "plan", tsmOpenAIModel, stageModelDefault, stageModelStatusFallback, "unknown_model"},
			{stageModelOriginStage, "review", stageModelDefault, stageModelDefault, stageModelStatusUnchanged, ""},
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("model_selected rows = %+v, want %+v", got, want)
		}
		if stages := tsmGetRunDetail(t, s, runID); len(stages) != 0 {
			t.Fatalf("v2 run detail stages = %v, want none", stages)
		}
	})

	t.Run("v1 stage view from the live writer", func(t *testing.T) {
		const claw = "claw-tsm-v1"
		runID := newClawRun(t, claw)
		if err := s.recordTaskRunStageEntered(claw, "plan", "Plan"); err != nil {
			t.Fatalf("enter plan: %v", err)
		}
		tick()
		s.recordModelSelected(claw, modelSelectedEvent{Origin: stageModelOriginStage, StageID: "plan", Requested: tsmOpenAIModel, Applied: tsmOpenAIModel, Generation: 20, Status: stageModelStatusApplied})
		tsmAssertDetailStages(t, tsmGetRunDetail(t, s, runID), []tsmStageModel{{"plan", tsmOpenAIModel, stageModelStatusApplied, "<absent>"}})

		tick()
		s.recordModelSelected(claw, modelSelectedEvent{Origin: stageModelOriginTurn, StageID: "plan", Requested: tsmOpenAIModel, Previous: tsmOpenAIModel, Generation: 21, Status: stageModelStatusFallback, FallbackReason: "model_not_found"})
		tick()
		if err := s.recordTaskRunStageEntered(claw, "review", "Review"); err != nil {
			t.Fatalf("enter review: %v", err)
		}
		tsmAssertDetailStages(t, tsmGetRunDetail(t, s, runID), []tsmStageModel{
			{"plan", tsmDefaultModel, stageModelStatusFallback, "model_not_found"},
			{"review", "<absent>", "<absent>", "<absent>"},
		})
	})
}
