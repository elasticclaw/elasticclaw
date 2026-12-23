package workflowv2_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	workflowv2 "github.com/elasticclaw/elasticclaw/pkg/hub/workflowv2"
	typesv2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
)

// stageModelWorkflowYAML is the v2 fixture of 04 §9.3: research and implement
// set a model, review has none, done is terminal. implement has no on_enter
// so its entry schedules nothing but the session model switch and the
// transition's own effect.
const stageModelWorkflowYAML = `
schema_version: 2
name: stage-models
enabled: true
initial_state: research
states:
  research:
    phase: plan
    model: openai/gpt-5.5
    on_enter:
      effects:
        - agent.task:
            prompt: Research the change.
  implement:
    phase: build
    model: anthropic/claude-haiku-4-5
  review:
    phase: review
    on_enter:
      effects:
        - agent.task:
            prompt: Review the change.
  done:
    phase: done
    terminal: true
transitions:
  researched:
    from: research
    on: agent.task.completed
    to: implement
    effects:
      - agent.task:
          prompt: Implement the change.
  implemented:
    from: implement
    on: custom.implemented
    to: review
  reviewed:
    from: review
    on: agent.task.completed
    to: done
events:
  custom.ping:
    clauses:
      - from: implement
        effects:
          - agent.task:
              prompt: Answer the ping.
`

// stageModelNoOnEnterInitialYAML starts in a state that sets a model and has
// no on_enter block at all.
const stageModelNoOnEnterInitialYAML = `
schema_version: 2
name: stage-models-bare-initial
enabled: true
initial_state: implement
states:
  implement:
    phase: build
    model: anthropic/claude-haiku-4-5
  done:
    phase: done
    terminal: true
transitions:
  implemented:
    from: implement
    on: custom.implemented
    to: done
`

type switchTestEffect struct {
	ID             string
	Kind           string
	Status         string
	OriginType     string
	OriginID       string
	DefinitionPath string
	EffectKey      string
	Payload        map[string]interface{}
	Receipt        map[string]interface{}
	SwitchAttempts int
}

func createStageModelRun(t *testing.T, store *workflowv2.Store, id, workflowYAML string) workflowv2.Run {
	t.Helper()
	run, err := store.CreateRun(context.Background(), workflowv2.CreateRunRequest{
		ID: id, TenantID: "tenant-1", InitialClawID: "claw-" + id,
		WorkspaceYAML: []byte(runtimeWorkspaceYAML), WorkflowYAML: []byte(workflowYAML),
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	return run
}

func runEffects(t *testing.T, db *sql.DB, runID string) []switchTestEffect {
	t.Helper()
	rows, err := db.Query(`SELECT id,kind,status,origin_type,origin_id,definition_path,effect_key,payload_json,receipt_json,switch_attempts
		FROM workflow_v2_effects WHERE run_id=? ORDER BY created_at,definition_path`, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []switchTestEffect
	for rows.Next() {
		var e switchTestEffect
		var payload, receipt string
		if err := rows.Scan(&e.ID, &e.Kind, &e.Status, &e.OriginType, &e.OriginID, &e.DefinitionPath, &e.EffectKey,
			&payload, &receipt, &e.SwitchAttempts); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(payload), &e.Payload); err != nil {
			t.Fatalf("payload %q: %v", payload, err)
		}
		if err := json.Unmarshal([]byte(receipt), &e.Receipt); err != nil {
			t.Fatalf("receipt %q: %v", receipt, err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func effectAt(t *testing.T, db *sql.DB, runID, definitionPath string) switchTestEffect {
	t.Helper()
	var found []switchTestEffect
	for _, e := range runEffects(t, db, runID) {
		if e.DefinitionPath == definitionPath {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		t.Fatalf("effects at %s = %+v, want exactly one", definitionPath, found)
	}
	return found[0]
}

func switchEffects(t *testing.T, db *sql.DB, runID string) []switchTestEffect {
	t.Helper()
	var out []switchTestEffect
	for _, e := range runEffects(t, db, runID) {
		if e.Kind == typesv2.EffectSessionModelSwitch {
			out = append(out, e)
		}
	}
	return out
}

func applyStageEvent(t *testing.T, store *workflowv2.Store, runID string, input workflowv2.EventInput) {
	t.Helper()
	result, err := store.ApplyEvent(context.Background(), runID, input)
	if err != nil || result.Disposition != typesv2.DispositionAccepted {
		t.Fatalf("event %s result=%#v err=%v", input.ID, result, err)
	}
}

func taskCompleted(id string, stateVersion uint64) workflowv2.EventInput {
	return workflowv2.EventInput{ID: id, Kind: "agent.task.completed", ExpectedStateVersion: version(stateVersion),
		Producer: workflowv2.ProducerAgent, Payload: map[string]interface{}{"task": map[string]interface{}{"result": "success"}}}
}

func customEvent(id, kind string) workflowv2.EventInput {
	return workflowv2.EventInput{ID: id, Kind: kind, Producer: workflowv2.ProducerCustom}
}

func mustClaim(t *testing.T, store *workflowv2.Store, worker string) *workflowv2.EffectClaim {
	t.Helper()
	claim, err := store.ClaimEffect(context.Background(), worker, time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim == nil {
		t.Fatal("no claimable effect")
	}
	return claim
}

func mustClaimNothing(t *testing.T, store *workflowv2.Store, worker string) {
	t.Helper()
	claim, err := store.ClaimEffect(context.Background(), worker, time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim != nil {
		t.Fatalf("claimed %s %s (%v) while it should be gated or absent", claim.Effect.Kind, claim.Effect.ID, claim.Effect.Payload)
	}
}

func complete(t *testing.T, store *workflowv2.Store, claim *workflowv2.EffectClaim, worker string, status workflowv2.EffectStatus) {
	t.Helper()
	req := workflowv2.CompleteEffectRequest{EffectID: claim.Effect.ID, AttemptID: claim.AttemptID, Worker: worker, Status: status}
	if status == workflowv2.EffectRetryableFailed {
		req.Error, req.RetryAfter = "claw unreachable", time.Second
	}
	if err := store.CompleteEffect(context.Background(), req); err != nil {
		t.Fatalf("complete %s: %v", claim.Effect.ID, err)
	}
}

func payloadModel(e switchTestEffect) string {
	model, _ := e.Payload["model"].(string)
	return model
}

// T-B4.2: one runtime switch per entry into a non-terminal state, beside the
// authored effects of that entry, which keep their definition paths.
func TestScheduleSessionModelSwitchEffect(t *testing.T) {
	t.Run("initial and transitions", func(t *testing.T) {
		db := openRuntimeDB(t)
		store := workflowv2.NewStore(db)
		run := createStageModelRun(t, store, "run-schedule", stageModelWorkflowYAML)

		initialTask := effectAt(t, db, run.ID, "states.research.on_enter.effects[0]")
		research := effectAt(t, db, run.ID, "states.research.model")
		if research.Kind != typesv2.EffectSessionModelSwitch || research.Status != "planned" || research.OriginType != "initial" {
			t.Fatalf("initial switch = %+v", research)
		}
		if research.Payload["state"] != "research" || payloadModel(research) != "openai/gpt-5.5" {
			t.Fatalf("initial switch payload = %v", research.Payload)
		}
		if research.OriginID != initialTask.OriginID {
			t.Fatalf("initial switch origin %q differs from its entry's agent.task origin %q", research.OriginID, initialTask.OriginID)
		}
		if initialTask.Kind != "agent.task" || len(runEffects(t, db, run.ID)) != 2 {
			t.Fatalf("initial effects = %+v, want the authored agent.task and one switch", runEffects(t, db, run.ID))
		}

		applyStageEvent(t, store, run.ID, taskCompleted("research-done", 1))
		transitionTask := effectAt(t, db, run.ID, "transitions.researched.effects[0]")
		implement := effectAt(t, db, run.ID, "states.implement.model")
		if implement.OriginType != "transition" || implement.OriginID != transitionTask.OriginID || implement.Status != "planned" {
			t.Fatalf("implement switch = %+v, transition effect origin %q", implement, transitionTask.OriginID)
		}
		if implement.Payload["state"] != "implement" || payloadModel(implement) != "anthropic/claude-haiku-4-5" {
			t.Fatalf("implement switch payload = %v", implement.Payload)
		}
		if implement.EffectKey == research.EffectKey {
			t.Fatal("two entries share one switch effect key")
		}

		// review sets no model: its switch resets the session to the default.
		applyStageEvent(t, store, run.ID, customEvent("implemented", "custom.implemented"))
		review := effectAt(t, db, run.ID, "states.review.model")
		if review.Payload["state"] != "review" || payloadModel(review) != "" {
			t.Fatalf("review switch payload = %v, want a reset (no model)", review.Payload)
		}
		effectAt(t, db, run.ID, "states.review.on_enter.effects[0]")

		// The terminal state plans no switch.
		applyStageEvent(t, store, run.ID, taskCompleted("review-done", 3))
		if got := len(switchEffects(t, db, run.ID)); got != 3 {
			t.Fatalf("switch effects after reaching done = %d, want 3 (research, implement, review)", got)
		}
	})

	t.Run("initial state without on_enter", func(t *testing.T) {
		db := openRuntimeDB(t)
		store := workflowv2.NewStore(db)
		run := createStageModelRun(t, store, "run-bare-initial", stageModelNoOnEnterInitialYAML)
		effects := runEffects(t, db, run.ID)
		if len(effects) != 1 || effects[0].Kind != typesv2.EffectSessionModelSwitch ||
			effects[0].DefinitionPath != "states.implement.model" || payloadModel(effects[0]) != "anthropic/claude-haiku-4-5" {
			t.Fatalf("effects = %+v, want only the implement switch", effects)
		}
		claim := mustClaim(t, store, "worker-1")
		if claim.Effect.Kind != typesv2.EffectSessionModelSwitch || claim.RunAttemptID != run.CurrentAttemptID || claim.RunAttemptID == "" {
			t.Fatalf("claim = %+v, want the switch carrying run attempt %q", claim, run.CurrentAttemptID)
		}
	})

	t.Run("workflow without models", func(t *testing.T) {
		db := openRuntimeDB(t)
		store := workflowv2.NewStore(db)
		run := createRuntimeRun(t, store, "run-no-models")
		applyStageEvent(t, store, run.ID, taskCompleted("build-done", 1))
		applyStageEvent(t, store, run.ID, workflowv2.EventInput{ID: "ci-fail", Kind: "ci.policy.evaluated",
			ExpectedStateVersion: version(2), Producer: workflowv2.ProducerCI,
			Facts:   map[string]interface{}{"ci.status": "failure"},
			Payload: map[string]interface{}{"ci": map[string]interface{}{"status": "failure"}}})
		if got := switchEffects(t, db, run.ID); len(got) != 0 {
			t.Fatalf("workflow without models scheduled switches: %+v", got)
		}
		// The authored task is claimable at once, as before Stage B.
		if claim := mustClaim(t, store, "worker-1"); claim.Effect.Kind != "agent.task" {
			t.Fatalf("claim = %+v, want agent.task", claim.Effect)
		}
	})
}

// T-B4.4: an entry's effects wait for its switch; other origins do not.
func TestClaimEffectGatesOnSessionModelSwitch(t *testing.T) {
	db := openRuntimeDB(t)
	store := workflowv2.NewStore(db)
	current := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return current })
	run := createStageModelRun(t, store, "run-gate", stageModelWorkflowYAML)

	// The on_enter agent.task waits for the research switch.
	sw := mustClaim(t, store, "worker-1")
	if sw.Effect.Kind != typesv2.EffectSessionModelSwitch {
		t.Fatalf("first claim = %s, want the switch ahead of its gated sibling", sw.Effect.Kind)
	}
	mustClaimNothing(t, store, "worker-2")
	complete(t, store, sw, "worker-1", workflowv2.EffectRetryableFailed)
	mustClaimNothing(t, store, "worker-2")

	// A retry that fails again keeps the gate closed; success opens it.
	current = current.Add(time.Second)
	sw = mustClaim(t, store, "worker-1")
	if sw.Effect.Kind != typesv2.EffectSessionModelSwitch || sw.Effect.AttemptCount != 2 {
		t.Fatalf("retry claim = %+v", sw.Effect)
	}
	mustClaimNothing(t, store, "worker-2")
	complete(t, store, sw, "worker-1", workflowv2.EffectSucceeded)
	task := mustClaim(t, store, "worker-2")
	if task.Effect.Kind != "agent.task" {
		t.Fatalf("claim after switch succeeded = %s, want agent.task", task.Effect.Kind)
	}
	complete(t, store, task, "worker-2", workflowv2.EffectSucceeded)

	// Transition effects share the entry's origin and are gated too.
	applyStageEvent(t, store, run.ID, taskCompleted("research-done", 1))
	sw = mustClaim(t, store, "worker-1")
	if sw.Effect.Kind != typesv2.EffectSessionModelSwitch || sw.Effect.Payload["state"] != "implement" {
		t.Fatalf("claim after transition = %+v, want the implement switch", sw.Effect)
	}
	mustClaimNothing(t, store, "worker-2")

	// An event clause's effects have their own origin: not gated.
	applyStageEvent(t, store, run.ID, customEvent("ping", "custom.ping"))
	ping := mustClaim(t, store, "worker-2")
	if ping.Effect.Kind != "agent.task" || ping.Effect.Payload["prompt"] != "Answer the ping." {
		t.Fatalf("event clause claim = %+v, want the ping agent.task", ping.Effect)
	}
	mustClaimNothing(t, store, "worker-3")

	complete(t, store, sw, "worker-1", workflowv2.EffectSucceeded)
	implementTask := mustClaim(t, store, "worker-3")
	if implementTask.Effect.Payload["prompt"] != "Implement the change." {
		t.Fatalf("claim after implement switch = %+v, want the transition's agent.task", implementTask.Effect)
	}
}

// T-B4.3: leaving a state completes its switch that has not run as
// superseded, so the gate never strands that entry's effects.
func TestTransitionSweepsOlderSwitchEffect(t *testing.T) {
	t.Run("planned", func(t *testing.T) {
		db := openRuntimeDB(t)
		store := workflowv2.NewStore(db)
		run := createStageModelRun(t, store, "run-sweep-planned", stageModelWorkflowYAML)

		applyStageEvent(t, store, run.ID, taskCompleted("research-done", 1))
		research := effectAt(t, db, run.ID, "states.research.model")
		if research.Status != "succeeded" || research.Receipt["status"] != "superseded" {
			t.Fatalf("research switch after leaving research = %+v", research)
		}
		if implement := effectAt(t, db, run.ID, "states.implement.model"); implement.Status != "planned" {
			t.Fatalf("destination switch = %+v, want planned", implement)
		}
		// The research agent.task now runs in implement: it waits for the
		// implement switch instead of its superseded one, and is not stranded.
		sw := mustClaim(t, store, "worker-1")
		if sw.Effect.Kind != typesv2.EffectSessionModelSwitch || sw.Effect.Payload["state"] != "implement" {
			t.Fatalf("claim after transition = %+v, want the implement switch", sw.Effect)
		}
		mustClaimNothing(t, store, "worker-2")
		complete(t, store, sw, "worker-1", workflowv2.EffectSucceeded)
		seen := map[string]bool{}
		for range 2 {
			claim := mustClaim(t, store, "worker-2")
			seen[stringValue(claim.Effect.Payload["prompt"])] = true
		}
		if !seen["Research the change."] || !seen["Implement the change."] {
			t.Fatalf("claimable after the implement switch = %v, want the research and implement tasks", seen)
		}
	})

	t.Run("retryable_failed", func(t *testing.T) {
		db := openRuntimeDB(t)
		store := workflowv2.NewStore(db)
		current := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
		store.SetClock(func() time.Time { return current })
		run := createStageModelRun(t, store, "run-sweep-retry", stageModelNoOnEnterInitialYAML)

		sw := mustClaim(t, store, "worker-1")
		complete(t, store, sw, "worker-1", workflowv2.EffectRetryableFailed)
		applyStageEvent(t, store, run.ID, customEvent("implemented", "custom.implemented"))
		got := effectAt(t, db, run.ID, "states.implement.model")
		if got.Status != "succeeded" || got.Receipt["status"] != "superseded" {
			t.Fatalf("retrying switch after leaving its state = %+v", got)
		}
		current = current.Add(time.Hour)
		mustClaimNothing(t, store, "worker-2")
	})

	t.Run("running switch is left to its worker", func(t *testing.T) {
		db := openRuntimeDB(t)
		store := workflowv2.NewStore(db)
		run := createStageModelRun(t, store, "run-sweep-running", stageModelWorkflowYAML)

		sw := mustClaim(t, store, "worker-1")
		applyStageEvent(t, store, run.ID, taskCompleted("research-done", 1))
		if got := effectAt(t, db, run.ID, "states.research.model"); got.Status != "running" {
			t.Fatalf("running switch after transition = %+v, want still running", got)
		}
		// Its worker can still record the (superseded) outcome.
		if err := store.CompleteEffect(context.Background(), workflowv2.CompleteEffectRequest{
			EffectID: sw.Effect.ID, AttemptID: sw.AttemptID, Worker: "worker-1", Status: workflowv2.EffectSucceeded,
			Receipt: map[string]interface{}{"status": "superseded"},
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func stringValue(v interface{}) string {
	s, _ := v.(string)
	return s
}

// T-B4.5: an expired switch is re-queued at once instead of waiting for a
// reconciler, keeps its persisted count, and other kinds still become unknown.
func TestSessionModelSwitchLeaseExpiryRetries(t *testing.T) {
	db := openRuntimeDB(t)
	store := workflowv2.NewStore(db)
	current := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return current })
	run := createStageModelRun(t, store, "run-expiry", stageModelWorkflowYAML)
	ctx := context.Background()

	// Research: switch succeeds, its agent.task is leased and will expire.
	sw := mustClaim(t, store, "worker-1")
	complete(t, store, sw, "worker-1", workflowv2.EffectSucceeded)
	task := mustClaim(t, store, "worker-1")
	if task.Effect.Kind != "agent.task" {
		t.Fatalf("claim = %s, want agent.task", task.Effect.Kind)
	}
	applyStageEvent(t, store, run.ID, taskCompleted("research-done", 1))

	// Implement switch: a counted attempt (registered claw) that loses its lease.
	counted := mustClaim(t, store, "worker-1")
	if counted.Effect.Kind != typesv2.EffectSessionModelSwitch {
		t.Fatalf("claim = %s, want the implement switch", counted.Effect.Kind)
	}
	if n, err := store.CountSessionModelSwitchAttempt(ctx, counted.Effect.ID, counted.AttemptID, "worker-1", true); err != nil || n != 1 {
		t.Fatalf("count = %d, %v; want 1", n, err)
	}

	current = current.Add(time.Minute + time.Millisecond)
	retry := mustClaim(t, store, "worker-2")
	if retry.Effect.ID != counted.Effect.ID || retry.Effect.AttemptCount != 2 {
		t.Fatalf("claim after expiry = %+v, want the expired switch re-claimed at once", retry.Effect)
	}
	var attemptStatus, attemptError string
	if err := db.QueryRow(`SELECT status,error FROM workflow_v2_effect_attempts WHERE id=?`, counted.AttemptID).
		Scan(&attemptStatus, &attemptError); err != nil {
		t.Fatal(err)
	}
	if attemptStatus != string(workflowv2.EffectUnknown) {
		t.Fatalf("expired switch attempt status = %q, want unknown", attemptStatus)
	}
	if got := effectAt(t, db, run.ID, "states.research.on_enter.effects[0]"); got.Status != string(workflowv2.EffectUnknown) {
		t.Fatalf("expired agent.task = %+v, want unknown (no automatic replay)", got)
	}
	// The count of the expired attempt is kept; an uncounted attempt adds nothing.
	if n, err := store.CountSessionModelSwitchAttempt(ctx, retry.Effect.ID, retry.AttemptID, "worker-2", false); err != nil || n != 1 {
		t.Fatalf("count after expiry = %d, %v; want 1 kept", n, err)
	}

	// An uncounted attempt (never-registered claw) that expires leaves it alone.
	current = current.Add(time.Minute + time.Millisecond)
	again := mustClaim(t, store, "worker-3")
	if again.Effect.ID != counted.Effect.ID || again.Effect.AttemptCount != 3 {
		t.Fatalf("second re-claim = %+v", again.Effect)
	}
	if got := effectAt(t, db, run.ID, "states.implement.model"); got.SwitchAttempts != 1 {
		t.Fatalf("switch_attempts = %d, want 1", got.SwitchAttempts)
	}
	// The gate opens once a later attempt succeeds.
	complete(t, store, again, "worker-3", workflowv2.EffectSucceeded)
	if next := mustClaim(t, store, "worker-3"); next.Effect.Payload["prompt"] != "Implement the change." {
		t.Fatalf("claim after switch = %+v, want the gated transition task", next.Effect)
	}
}

// The cap counter is bound to the live lease and undoable on completion.
func TestCountSessionModelSwitchAttempt(t *testing.T) {
	db := openRuntimeDB(t)
	store := workflowv2.NewStore(db)
	current := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return current })
	run := createStageModelRun(t, store, "run-count", stageModelNoOnEnterInitialYAML)
	ctx := context.Background()

	claim := mustClaim(t, store, "worker-1")
	if _, err := store.CountSessionModelSwitchAttempt(ctx, claim.Effect.ID, claim.AttemptID, "worker-other", true); err == nil {
		t.Fatal("a worker without the lease counted an attempt")
	}
	for want := 1; want <= 2; want++ {
		if n, err := store.CountSessionModelSwitchAttempt(ctx, claim.Effect.ID, claim.AttemptID, "worker-1", true); err != nil || n != want {
			t.Fatalf("count = %d, %v; want %d", n, err, want)
		}
	}
	// A lock-timeout completion takes back this attempt's increment.
	if err := store.CompleteEffect(ctx, workflowv2.CompleteEffectRequest{
		EffectID: claim.Effect.ID, AttemptID: claim.AttemptID, Worker: "worker-1",
		Status: workflowv2.EffectRetryableFailed, Error: "lock_timeout", UndoSwitchAttempt: true,
	}); err != nil {
		t.Fatal(err)
	}
	if got := effectAt(t, db, run.ID, "states.implement.model"); got.SwitchAttempts != 1 || got.Status != "retryable_failed" {
		t.Fatalf("after undo = %+v, want switch_attempts 1, retryable_failed", got)
	}
	// After the lease is gone the counter can no longer move.
	if _, err := store.CountSessionModelSwitchAttempt(ctx, claim.Effect.ID, claim.AttemptID, "worker-1", true); err == nil {
		t.Fatal("a completed attempt was counted")
	}
	// The undo never drives the counter below zero.
	next := mustClaim(t, store, "worker-1")
	if _, err := db.Exec(`UPDATE workflow_v2_effects SET switch_attempts=0 WHERE id=?`, next.Effect.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteEffect(ctx, workflowv2.CompleteEffectRequest{
		EffectID: next.Effect.ID, AttemptID: next.AttemptID, Worker: "worker-1",
		Status: workflowv2.EffectRetryableFailed, Error: "lock_timeout", UndoSwitchAttempt: true,
	}); err != nil {
		t.Fatal(err)
	}
	if got := effectAt(t, db, run.ID, "states.implement.model"); got.SwitchAttempts != 0 {
		t.Fatalf("switch_attempts = %d, want 0", got.SwitchAttempts)
	}
}

// T-B4.16: a pre-B store with effect rows gains switch_attempts at 0.
func TestMigrateAddsSwitchAttemptsColumn(t *testing.T) {
	db := openRuntimeDB(t)
	store := workflowv2.NewStore(db)
	run := createRuntimeRun(t, store, "run-pre-b")
	if _, err := db.Exec(`ALTER TABLE workflow_v2_effects DROP COLUMN switch_attempts`); err != nil {
		t.Fatalf("simulate pre-B schema: %v", err)
	}
	for i := range 2 {
		if err := workflowv2.Migrate(db); err != nil {
			t.Fatalf("migrate run %d: %v", i+1, err)
		}
	}
	var notNull int
	var dflt sql.NullString
	if err := db.QueryRow(`SELECT "notnull",dflt_value FROM pragma_table_info('workflow_v2_effects') WHERE name='switch_attempts'`).
		Scan(&notNull, &dflt); err != nil {
		t.Fatalf("switch_attempts column: %v", err)
	}
	if notNull != 1 || dflt.String != "0" {
		t.Fatalf("switch_attempts notnull/default = %d/%q", notNull, dflt.String)
	}
	effects := runEffects(t, db, run.ID)
	if len(effects) == 0 {
		t.Fatal("existing effect rows lost")
	}
	for _, e := range effects {
		if e.SwitchAttempts != 0 {
			t.Fatalf("existing row %s switch_attempts = %d, want 0", e.ID, e.SwitchAttempts)
		}
	}
}
