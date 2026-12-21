package hub

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/hub/workflowv2"
	"github.com/elasticclaw/elasticclaw/pkg/types"
	typesv2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

// Phase B4 (04 §5): the hub side of the v2 session.model_switch effect. The
// fake bridge, claw rows and event readers are the sm* fixtures of
// stage_model_test.go (04 §9).

const v2smWorker = "v2sm-worker"

// v2smCap is the cap of B-D11 (12 counted attempts), written out so a change
// of the production constant fails these tests.
const v2smCap = 12

const v2smWorkspaceYAML = `
schema_version: 2
name: engineering
repositories:
  primary:
    provider: github
    repository: org/repo
`

// v2smWorkflowYAML is the v2 fixture of 04 §9.3: research and implement set
// a model, review has none (reset), done is terminal.
const v2smWorkflowYAML = `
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
`

// v2smResetFirstYAML starts in a state without a model.
const v2smResetFirstYAML = `
schema_version: 2
name: stage-models-reset-first
enabled: true
initial_state: review
states:
  review:
    phase: review
    on_enter:
      effects:
        - agent.task:
            prompt: Review the change.
  implement:
    phase: build
    model: anthropic/claude-haiku-4-5
  done:
    phase: done
    terminal: true
transitions:
  reviewed:
    from: review
    on: agent.task.completed
    to: implement
  implemented:
    from: implement
    on: agent.task.completed
    to: done
`

const v2smNoModelYAML = `
schema_version: 2
name: no-models
enabled: true
initial_state: build
states:
  build:
    phase: build
    on_enter:
      effects:
        - agent.task:
            prompt: Build it.
  done:
    phase: done
    terminal: true
transitions:
  built:
    from: build
    on: agent.task.completed
    to: done
`

// v2smConnect registers a fake v2 bridge (conversation.v1 + control.v2, so
// a claw bound to an active v2 run is accepted), with or without
// session.model, answering session_model frames with reply (nil: never).
func v2smConnect(t *testing.T, s *Server, ts *httptest.Server, clawID string, capable bool, reply smReply) *smBridge {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/claw/ws", nil)
	if err != nil {
		t.Fatalf("dial claw websocket: %v", err)
	}
	conn.SetReadLimit(1 << 22)
	ready := false
	caps := []string{}
	if capable {
		caps = append(caps, types.CapabilitySessionModel)
	}
	if err := wsjson.Write(ctx, conn, types.WSMessage{Type: "register", Payload: types.RegisterPayload{
		ClawID: clawID, Name: clawID, Template: "elasticclaw", Token: "claw-token", GatewayReady: &ready,
		BridgeVersion: "test", Protocols: []string{typesv2.ProtocolConversationV1, typesv2.ProtocolControlV2}, Capabilities: caps,
	}}); err != nil {
		t.Fatalf("register claw: %v", err)
	}
	var ack types.WSMessage
	if err := wsjson.Read(ctx, conn, &ack); err != nil || ack.Type != "registered" {
		t.Fatalf("read registration ack: type=%q err=%v", ack.Type, err)
	}
	b := &smBridge{t: t, s: s, clawID: clawID, reply: reply, done: make(chan struct{}), conn: conn}
	go b.readLoop()
	t.Cleanup(b.close)
	b.awaitRegistered()
	return b
}

func v2smRun(t *testing.T, s *Server, runID, clawID, workflowYAML string) workflowv2.Run {
	t.Helper()
	run, err := s.workflowV2Store().CreateRun(context.Background(), workflowv2.CreateRunRequest{
		ID: runID, TenantID: "test-tenant-id", InitialClawID: clawID,
		WorkspaceYAML: []byte(v2smWorkspaceYAML), WorkflowYAML: []byte(workflowYAML),
	})
	if err != nil {
		t.Fatalf("create run %s: %v", runID, err)
	}
	return run
}

func v2smEvent(t *testing.T, s *Server, runID string, input workflowv2.EventInput) {
	t.Helper()
	result, err := s.workflowV2Store().ApplyEvent(context.Background(), runID, input)
	if err != nil || result.Disposition != typesv2.DispositionAccepted {
		t.Fatalf("event %s result=%#v err=%v", input.ID, result, err)
	}
}

func v2smTaskCompleted(id string, stateVersion uint64) workflowv2.EventInput {
	return workflowv2.EventInput{ID: id, Kind: "agent.task.completed", ExpectedStateVersion: &stateVersion,
		Producer: workflowv2.ProducerAgent, Payload: map[string]interface{}{"task": map[string]interface{}{"result": "success"}}}
}

func v2smMarkRegistered(t *testing.T, s *Server, clawID, status string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE claws SET last_seen=?, status=? WHERE id=?`, now(), status, clawID); err != nil {
		t.Fatal(err)
	}
}

type v2smEffectRow struct {
	ID             string
	Status         string
	Receipt        map[string]any
	ReceiptRaw     string
	AttemptCount   int
	SwitchAttempts int
	NextAttemptAt  int64
	UpdatedAt      int64
	LastError      string
}

func v2smEffect(t *testing.T, s *Server, runID, definitionPath string) v2smEffectRow {
	t.Helper()
	var r v2smEffectRow
	if err := s.db.QueryRow(`SELECT id,status,receipt_json,attempt_count,switch_attempts,next_attempt_at,updated_at,last_error
		FROM workflow_v2_effects WHERE run_id=? AND definition_path=?`, runID, definitionPath).Scan(
		&r.ID, &r.Status, &r.ReceiptRaw, &r.AttemptCount, &r.SwitchAttempts, &r.NextAttemptAt, &r.UpdatedAt, &r.LastError); err != nil {
		t.Fatalf("effect %s of run %s: %v", definitionPath, runID, err)
	}
	if err := json.Unmarshal([]byte(r.ReceiptRaw), &r.Receipt); err != nil {
		t.Fatalf("receipt %q: %v", r.ReceiptRaw, err)
	}
	return r
}

func v2smSwitch(t *testing.T, s *Server, runID, state string) v2smEffectRow {
	t.Helper()
	return v2smEffect(t, s, runID, "states."+state+".model")
}

// v2smSettled waits for the switch goroutine to record its outcome.
func v2smSettled(t *testing.T, s *Server, runID, state string) v2smEffectRow {
	t.Helper()
	var row v2smEffectRow
	smEventually(t, func() bool {
		row = v2smSwitch(t, s, runID, state)
		return row.Status != string(workflowv2.EffectRunning) && row.Status != string(workflowv2.EffectPlanned)
	}, "session model switch of "+state+" settled")
	return row
}

func v2smDrain(t *testing.T, s *Server) {
	t.Helper()
	if err := s.drainWorkflowV2Effects(context.Background(), v2smWorker); err != nil {
		t.Fatalf("drain: %v", err)
	}
}

// v2smAssertReceipt checks a succeeded switch receipt: every key present.
func v2smAssertReceipt(t *testing.T, row v2smEffectRow, status, requested, applied, reason string, resetUnconfirmed bool) {
	t.Helper()
	if row.Status != string(workflowv2.EffectSucceeded) {
		t.Fatalf("effect status = %q (%s), want succeeded", row.Status, row.LastError)
	}
	want := map[string]any{"status": status, "requested_model": requested, "applied_model": applied,
		"fallback_reason": reason, "reset_unconfirmed": resetUnconfirmed}
	if len(row.Receipt) != len(want) {
		t.Fatalf("receipt = %s, want exactly the keys of %v", row.ReceiptRaw, want)
	}
	for k, v := range want {
		if got, ok := row.Receipt[k]; !ok || got != v {
			t.Fatalf("receipt[%s] = %v (present %v), want %v; receipt %s", k, got, ok, v, row.ReceiptRaw)
		}
	}
}

func v2smAssertRetry(t *testing.T, row v2smEffectRow) {
	t.Helper()
	if row.Status != string(workflowv2.EffectRetryableFailed) {
		t.Fatalf("effect status = %q, want retryable_failed (receipt %s)", row.Status, row.ReceiptRaw)
	}
	if got := time.Duration(row.NextAttemptAt-row.UpdatedAt) * time.Millisecond; got != workflowV2EffectRetry {
		t.Fatalf("retry delay = %v, want %v", got, workflowV2EffectRetry)
	}
}

// v2smStepper drives switch attempts one by one on a store with a fake clock,
// as the worker goroutine does, so the 5 s retry and the lease need no sleeps.
type v2smStepper struct {
	t     *testing.T
	s     *Server
	store *workflowv2.Store
	mu    sync.Mutex
	now   time.Time
}

func newV2smStepper(t *testing.T, s *Server) *v2smStepper {
	st := &v2smStepper{t: t, s: s, now: time.Now()}
	st.store = workflowv2.NewStore(s.db)
	st.store.SetClock(func() time.Time {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.now
	})
	return st
}

func (st *v2smStepper) advance(d time.Duration) {
	st.mu.Lock()
	st.now = st.now.Add(d)
	st.mu.Unlock()
}

func (st *v2smStepper) claim() *workflowv2.EffectClaim {
	st.t.Helper()
	claim, err := st.store.ClaimEffect(context.Background(), v2smWorker, workflowV2EffectLease)
	if err != nil {
		st.t.Fatalf("claim: %v", err)
	}
	return claim
}

func (st *v2smStepper) claimSwitch() *workflowv2.EffectClaim {
	st.t.Helper()
	claim := st.claim()
	if claim == nil || claim.Effect.Kind != typesv2.EffectSessionModelSwitch {
		st.t.Fatalf("claim = %+v, want a session.model_switch", claim)
	}
	return claim
}

// run executes one claimed attempt the way runWorkflowV2SessionModelSwitch
// does, without completing it.
func (st *v2smStepper) run(ctx context.Context, claim *workflowv2.EffectClaim) workflowv2.CompleteEffectRequest {
	req := st.s.workflowV2SessionModelSwitch(ctx, st.store, v2smWorker, *claim)
	req.EffectID, req.AttemptID, req.Worker = claim.Effect.ID, claim.AttemptID, v2smWorker
	return req
}

// attempt claims, runs and completes one switch attempt, then moves the clock
// past the retry delay.
func (st *v2smStepper) attempt() workflowv2.CompleteEffectRequest {
	st.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := st.run(ctx, st.claimSwitch())
	if err := st.store.CompleteEffect(context.Background(), req); err != nil {
		st.t.Fatalf("complete: %v", err)
	}
	st.advance(workflowV2EffectRetry)
	return req
}

func v2smSetWait(t *testing.T, target *time.Duration, d time.Duration) {
	prev := *target
	*target = d
	t.Cleanup(func() { *target = prev })
}

// T-B4.6: every outcome of one switch attempt and the effect it records.
func TestWorkflowV2SessionModelEffectOutcomes(t *testing.T) {
	t.Run("applied", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "v2sm-applied", smClawOpts{})
		b := v2smConnect(t, s, ts, "v2sm-applied", true, smApply)
		v2smRun(t, s, "run-applied", "v2sm-applied", v2smWorkflowYAML)

		v2smDrain(t, s)
		row := v2smSettled(t, s, "run-applied", "research")
		v2smAssertReceipt(t, row, stageModelStatusApplied, smOpenAIModel, smOpenAIModel, "", false)
		frames := b.sessionModels()
		if len(frames) != 1 || smWire(frames[0]) != smOpenAIModel || frames[0].StageID != "research" {
			t.Fatalf("session_model frames = %+v", frames)
		}
		if got := smRow(t, s, "v2sm-applied"); got.Desired != smOpenAIModel || got.Applied != smOpenAIModel {
			t.Fatalf("claw model = %+v", got)
		}
		// The gate is open: the entry's agent.task is claimed next.
		v2smDrain(t, s)
		if task := v2smEffect(t, s, "run-applied", "states.research.on_enter.effects[0]"); task.AttemptCount == 0 {
			t.Fatalf("agent.task not claimed after the switch succeeded: %+v", task)
		}
	})

	t.Run("pending", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "v2sm-pending", smClawOpts{})
		v2smConnect(t, s, ts, "v2sm-pending", true, smStatus(types.SessionModelStatusPending))
		v2smRun(t, s, "run-pending", "v2sm-pending", v2smWorkflowYAML)

		v2smDrain(t, s)
		v2smAssertReceipt(t, v2smSettled(t, s, "run-pending", "research"),
			stageModelStatusPending, smOpenAIModel, smOpenAIModel, "", false)
	})

	t.Run("unchanged", func(t *testing.T) {
		// A bridge without session.model, already on the default, and a state
		// without model: nothing to send.
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "v2sm-unchanged", smClawOpts{})
		b := v2smConnect(t, s, ts, "v2sm-unchanged", false, nil)
		v2smRun(t, s, "run-unchanged", "v2sm-unchanged", v2smResetFirstYAML)

		v2smDrain(t, s)
		v2smAssertReceipt(t, v2smSettled(t, s, "run-unchanged", "review"),
			stageModelStatusUnchanged, stageModelDefault, stageModelDefault, "", false)
		if frames := b.sessionModels(); len(frames) != 0 {
			t.Fatalf("session_model frames = %+v, want none", frames)
		}
	})

	t.Run("superseded", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "v2sm-superseded", smClawOpts{})
		b := v2smConnect(t, s, ts, "v2sm-superseded", true, smApply)
		v2smRun(t, s, "run-superseded", "v2sm-superseded", v2smWorkflowYAML)
		store := s.workflowV2Store()
		claim, err := store.ClaimEffect(context.Background(), v2smWorker, workflowV2EffectLease)
		if err != nil || claim == nil || claim.Effect.Kind != typesv2.EffectSessionModelSwitch {
			t.Fatalf("claim = %+v, %v", claim, err)
		}
		// The run leaves research while its switch is leased.
		v2smEvent(t, s, "run-superseded", v2smTaskCompleted("research-done", 1))
		s.runWorkflowV2SessionModelSwitch(context.Background(), store, v2smWorker, *claim)

		v2smAssertReceipt(t, v2smSwitch(t, s, "run-superseded", "research"),
			stageModelStatusSuperseded, smOpenAIModel, stageModelDefault, "", false)
		if frames := b.sessionModels(); len(frames) != 0 {
			t.Fatalf("a superseded switch sent %+v", frames)
		}
		if got := smRow(t, s, "v2sm-superseded"); got.Desired == smOpenAIModel {
			t.Fatalf("superseded switch stored the old state's model: %+v", got)
		}
	})

	t.Run("fallback after rejection", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "v2sm-rejected", smClawOpts{})
		b := v2smConnect(t, s, ts, "v2sm-rejected", true, smSeq(smReject("invalid model: openai/"), smApply))
		v2smRun(t, s, "run-rejected", "v2sm-rejected", v2smWorkflowYAML)

		v2smDrain(t, s)
		row := v2smSettled(t, s, "run-rejected", "research")
		v2smAssertReceipt(t, row, stageModelStatusFallback, smOpenAIModel, stageModelDefault, stageModelReasonPatchRejected, false)
		if seq := b.sequence(); len(seq) != 2 || seq[0] != "model:"+smOpenAIModel || seq[1] != "model:null" {
			t.Fatalf("frames = %v, want the switch then its reset", seq)
		}
		if got := smRow(t, s, "v2sm-rejected"); got.Desired != stageModelDefault || got.Applied != stageModelDefault {
			t.Fatalf("claw after fallback = %+v", got)
		}
		v2smDrain(t, s)
		if task := v2smEffect(t, s, "run-rejected", "states.research.on_enter.effects[0]"); task.AttemptCount == 0 {
			t.Fatal("a fallback did not open the gate")
		}
	})

	t.Run("deferred", func(t *testing.T) {
		s, _ := smServer(t, nil)
		smInsertClaw(t, s, "v2sm-deferred", smClawOpts{})
		v2smMarkRegistered(t, s, "v2sm-deferred", "offline")
		v2smRun(t, s, "run-deferred", "v2sm-deferred", v2smWorkflowYAML)

		v2smDrain(t, s)
		row := v2smSettled(t, s, "run-deferred", "research")
		v2smAssertRetry(t, row)
		if row.SwitchAttempts != 1 {
			t.Fatalf("switch_attempts = %d, want 1 (registered claw)", row.SwitchAttempts)
		}
		if evs := smEventsWithStatus(t, s, "v2sm-deferred", stageModelStatusDeferred); len(evs) != 1 {
			t.Fatalf("deferred events = %d, want 1", len(evs))
		}
		// The gate stays closed while the switch retries.
		v2smDrain(t, s)
		if task := v2smEffect(t, s, "run-deferred", "states.research.on_enter.effects[0]"); task.AttemptCount != 0 {
			t.Fatal("agent.task claimed while its switch is deferred")
		}
	})

	for name, setup := range map[string]func(t *testing.T, s *Server){
		"claw_gone missing row": func(*testing.T, *Server) {},
		"claw_gone deleted row": func(t *testing.T, s *Server) {
			smInsertClaw(t, s, "v2sm-gone", smClawOpts{})
			if _, err := s.db.Exec(`UPDATE claws SET status='deleted' WHERE id=?`, "v2sm-gone"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := smServer(t, nil)
			setup(t, s)
			v2smRun(t, s, "run-gone", "v2sm-gone", v2smWorkflowYAML)
			v2smDrain(t, s)
			row := v2smSettled(t, s, "run-gone", "research")
			if row.Status != string(workflowv2.EffectSucceeded) || row.Receipt["status"] != "claw_gone" {
				t.Fatalf("switch for a gone claw = %+v", row)
			}
		})
	}

	t.Run("inactive", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "v2sm-inactive", smClawOpts{StageModels: "NULL"})
		b := v2smConnect(t, s, ts, "v2sm-inactive", true, smApply)
		v2smRun(t, s, "run-inactive", "v2sm-inactive", v2smWorkflowYAML)

		v2smDrain(t, s)
		row := v2smSettled(t, s, "run-inactive", "research")
		if row.Status != string(workflowv2.EffectSucceeded) || row.Receipt["status"] != "inactive" {
			t.Fatalf("switch on a claw without stage_models = %+v", row)
		}
		if evs := smEvents(t, s, "v2sm-inactive"); len(evs) != 0 {
			t.Fatalf("inactive switch recorded events: %+v", evs)
		}
		if frames := b.sessionModels(); len(frames) != 0 {
			t.Fatalf("inactive switch sent %+v", frames)
		}
	})

	t.Run("run without attempt", func(t *testing.T) {
		s, _ := smServer(t, nil)
		v2smRun(t, s, "run-unbound", "", v2smWorkflowYAML)
		v2smDrain(t, s)
		row := v2smSettled(t, s, "run-unbound", "research")
		v2smAssertRetry(t, row)
		if row.SwitchAttempts != 0 {
			t.Fatalf("switch_attempts = %d, want 0", row.SwitchAttempts)
		}
	})
}

// T-B4.6: the worker hands the switch to a goroutine and keeps claiming.
func TestWorkflowV2SessionModelSwitchDoesNotBlockWorker(t *testing.T) {
	s, ts := smServer(t, nil)
	smInsertClaw(t, s, "v2sm-slow", smClawOpts{})
	b := v2smConnect(t, s, ts, "v2sm-slow", true, smWithhold)
	v2smRun(t, s, "run-slow", "v2sm-slow", v2smWorkflowYAML)
	insertTestClaw(t, s.db, "v2sm-other")
	v2smRun(t, s, "run-other", "v2sm-other", v2smNoModelYAML)

	v2smDrain(t, s)
	frame := b.waitSessionModels(1)[0]
	if row := v2smSwitch(t, s, "run-slow", "research"); row.Status != string(workflowv2.EffectRunning) {
		t.Fatalf("switch = %+v, want still running while its ack is withheld", row)
	}
	if task := v2smEffect(t, s, "run-other", "states.build.on_enter.effects[0]"); task.AttemptCount != 1 {
		t.Fatalf("other run's agent.task attempts = %d, want claimed while the switch waits", task.AttemptCount)
	}

	b.sendAck(*smApply(frame))
	v2smAssertReceipt(t, v2smSettled(t, s, "run-slow", "research"),
		stageModelStatusApplied, smOpenAIModel, smOpenAIModel, "", false)
}

// T-B4.12: a v2 fallback completes the effect only after its reset ack, or
// after the reset wait, recording reset_unconfirmed only in the receipt.
func TestWorkflowV2FallbackWaitsForResetAck(t *testing.T) {
	t.Run("completes after the reset ack", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "v2sm-reset-ack", smClawOpts{})
		b := v2smConnect(t, s, ts, "v2sm-reset-ack", true, smSeq(smReject("invalid model"), smWithhold))
		v2smRun(t, s, "run-reset-ack", "v2sm-reset-ack", v2smWorkflowYAML)

		v2smDrain(t, s)
		reset := b.waitSessionModels(2)[1]
		if reset.Model != nil {
			t.Fatalf("second frame = %+v, want the reset", reset)
		}
		if row := v2smSwitch(t, s, "run-reset-ack", "research"); row.Status != string(workflowv2.EffectRunning) {
			t.Fatalf("switch = %+v, want running until the reset ack", row)
		}
		v2smDrain(t, s)
		if task := v2smEffect(t, s, "run-reset-ack", "states.research.on_enter.effects[0]"); task.AttemptCount != 0 {
			t.Fatal("agent.task claimed before the reset ack")
		}
		b.sendAck(*smApply(reset))
		v2smAssertReceipt(t, v2smSettled(t, s, "run-reset-ack", "research"),
			stageModelStatusFallback, smOpenAIModel, stageModelDefault, stageModelReasonPatchRejected, false)
	})

	t.Run("reset ack withheld", func(t *testing.T) {
		v2smSetWait(t, &stageModelResetWait, 200*time.Millisecond)
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "v2sm-reset-lost", smClawOpts{})
		v2smConnect(t, s, ts, "v2sm-reset-lost", true, smSeq(smReject("invalid model"), smWithhold))
		v2smRun(t, s, "run-reset-lost", "v2sm-reset-lost", v2smWorkflowYAML)

		v2smDrain(t, s)
		v2smAssertReceipt(t, v2smSettled(t, s, "run-reset-lost", "research"),
			stageModelStatusFallback, smOpenAIModel, stageModelDefault, stageModelReasonPatchRejected, true)
		falls := smEventsWithStatus(t, s, "v2sm-reset-lost", stageModelStatusFallback)
		if len(falls) != 1 {
			t.Fatalf("fallback events = %d, want 1", len(falls))
		}
		if _, ok := falls[0].Detail["reset_unconfirmed"]; ok {
			t.Fatalf("fallback event carries reset_unconfirmed: %s", falls[0].Raw)
		}
		if !strings.Contains(falls[0].str("error"), "reset not confirmed") {
			t.Fatalf("fallback event error = %q, want it to state the reset was not confirmed", falls[0].str("error"))
		}
	})

	t.Run("no reset-capable connection", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "v2sm-no-cap", smClawOpts{})
		v2smConnect(t, s, ts, "v2sm-no-cap", false, nil)
		v2smRun(t, s, "run-no-cap", "v2sm-no-cap", v2smWorkflowYAML)

		v2smDrain(t, s)
		v2smAssertReceipt(t, v2smSettled(t, s, "run-no-cap", "research"),
			stageModelStatusFallback, smOpenAIModel, stageModelDefault, stageModelReasonBridgeLacksCapability, true)
	})
}

// T-B4.9: a connected claw that times out ends in one attempt.
func TestSessionModelSwitchConnectedNeverRetries(t *testing.T) {
	v2smSetWait(t, &sessionModelWait, 200*time.Millisecond)
	v2smSetWait(t, &stageModelResetWait, 200*time.Millisecond)
	s, ts := smServer(t, nil)
	smInsertClaw(t, s, "v2sm-timeout", smClawOpts{})
	b := v2smConnect(t, s, ts, "v2sm-timeout", true, smWithhold)
	v2smRun(t, s, "run-timeout", "v2sm-timeout", v2smWorkflowYAML)

	st := newV2smStepper(t, s)
	st.attempt()
	v2smAssertReceipt(t, v2smSwitch(t, s, "run-timeout", "research"),
		stageModelStatusFallback, smOpenAIModel, stageModelDefault, stageModelReasonTimeout, true)
	if row := v2smSwitch(t, s, "run-timeout", "research"); row.AttemptCount != 1 {
		t.Fatalf("attempts = %d, want 1", row.AttemptCount)
	}
	if seq := b.sequence(); len(seq) != 2 || seq[1] != "model:null" {
		t.Fatalf("frames = %v, want the switch and one reset", seq)
	}
}

// T-B4.7: attempts against a claw that never registered never count.
func TestSessionModelSwitchCapNotConsumedWhileProvisioning(t *testing.T) {
	for _, status := range []string{"provisioning", "pending", "starting"} {
		t.Run(status, func(t *testing.T) {
			s, ts := smServer(t, nil)
			clawID := "v2sm-prov-" + status
			smInsertClaw(t, s, clawID, smClawOpts{})
			if _, err := s.db.Exec(`UPDATE claws SET status=?, last_seen=NULL WHERE id=?`, status, clawID); err != nil {
				t.Fatal(err)
			}
			v2smRun(t, s, "run-prov", clawID, v2smWorkflowYAML)
			st := newV2smStepper(t, s)

			for i := 1; i <= 20; i++ {
				st.attempt()
				row := v2smSwitch(t, s, "run-prov", "research")
				if row.Status != string(workflowv2.EffectRetryableFailed) || row.SwitchAttempts != 0 {
					t.Fatalf("attempt %d: %+v, want retryable_failed with switch_attempts 0", i, row)
				}
			}
			// Two attempts that lose their lease before completing.
			for range 2 {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				claim := st.claimSwitch()
				req := st.run(ctx, claim)
				cancel()
				st.advance(workflowV2EffectLease + time.Second)
				if err := st.store.CompleteEffect(context.Background(), req); err == nil {
					t.Fatal("completion after lease expiry succeeded")
				}
			}
			row := v2smSwitch(t, s, "run-prov", "research")
			if row.SwitchAttempts != 0 || row.Status == string(workflowv2.EffectSucceeded) {
				t.Fatalf("after 22 provisioning attempts: %+v", row)
			}
			if evs := smEventsWithStatus(t, s, clawID, stageModelStatusFallback); len(evs) != 0 {
				t.Fatalf("provisioning claw fell back: %+v", evs)
			}
			if evs := smEventsWithStatus(t, s, clawID, stageModelStatusDeferred); len(evs) != 1 {
				t.Fatalf("deferred events = %d, want 1 (first attempt only)", len(evs))
			}

			// The claw registers: the next attempt applies the state's model.
			v2smConnect(t, s, ts, clawID, true, smApply)
			st.attempt()
			v2smAssertReceipt(t, v2smSwitch(t, s, "run-prov", "research"),
				stageModelStatusApplied, smOpenAIModel, smOpenAIModel, "", false)
		})
	}
}

// v2smAssertUnreachableFallback checks the cap's fallback: receipt, claw
// row, one fallback event stating the unconfirmed reset, one notice, and the
// entry's agent.task released.
func v2smAssertUnreachableFallback(t *testing.T, s *Server, st *v2smStepper, clawID, runID string, prevGen int64) {
	t.Helper()
	row := v2smSwitch(t, s, runID, "research")
	v2smAssertReceipt(t, row, stageModelStatusFallback, smOpenAIModel, stageModelDefault, stageModelReasonClawUnreachable, true)
	if row.SwitchAttempts != v2smCap {
		t.Fatalf("switch_attempts = %d, want %d", row.SwitchAttempts, v2smCap)
	}
	claw := smRow(t, s, clawID)
	if claw.Desired != stageModelDefault || claw.Gen <= prevGen {
		t.Fatalf("claw after cap = %+v, want desired default above generation %d", claw, prevGen)
	}
	falls := smEventsWithStatus(t, s, clawID, stageModelStatusFallback)
	if len(falls) != 1 || falls[0].str("fallback_reason") != stageModelReasonClawUnreachable {
		t.Fatalf("fallback events = %+v", falls)
	}
	if _, ok := falls[0].Detail["reset_unconfirmed"]; ok {
		t.Fatalf("fallback event carries reset_unconfirmed: %s", falls[0].Raw)
	}
	if falls[0].str("error") == "" {
		t.Fatalf("fallback event = %s, want an error text for the unconfirmed reset", falls[0].Raw)
	}
	if notices := smNotices(t, s, clawID); len(notices) != 1 {
		t.Fatalf("notices = %q, want 1", notices)
	}
	if next := st.claim(); next == nil || next.Effect.Kind != "agent.task" {
		t.Fatalf("claim after cap fallback = %+v, want the gated agent.task", next)
	}
}

// T-B4.8: registered, unreachable claw: 11 counted retries, fallback at 12.
func TestSessionModelSwitchCapAfterRegisteredUnreachable(t *testing.T) {
	for _, status := range []string{"offline", "starting"} {
		t.Run(status, func(t *testing.T) {
			s, _ := smServer(t, nil)
			clawID := "v2sm-unreach-" + status
			smInsertClaw(t, s, clawID, smClawOpts{})
			v2smMarkRegistered(t, s, clawID, status)
			v2smRun(t, s, "run-unreach", clawID, v2smWorkflowYAML)
			st := newV2smStepper(t, s)

			var gen int64
			for i := 1; i < v2smCap; i++ {
				st.attempt()
				row := v2smSwitch(t, s, "run-unreach", "research")
				if row.Status != string(workflowv2.EffectRetryableFailed) || row.SwitchAttempts != i {
					t.Fatalf("attempt %d: %+v, want retryable_failed with switch_attempts %d", i, row, i)
				}
				gen = smRow(t, s, clawID).Gen
			}
			st.attempt()
			v2smAssertUnreachableFallback(t, s, st, clawID, "run-unreach", gen)
			if evs := smEventsWithStatus(t, s, clawID, stageModelStatusDeferred); len(evs) != 1 {
				t.Fatalf("deferred events = %d, want 1", len(evs))
			}
		})
	}
}

// T-B4.17: the count starts with the first registration.
func TestSessionModelSwitchCountStartsAtRegistration(t *testing.T) {
	s, _ := smServer(t, nil)
	smInsertClaw(t, s, "v2sm-late-reg", smClawOpts{})
	v2smRun(t, s, "run-late-reg", "v2sm-late-reg", v2smWorkflowYAML)
	st := newV2smStepper(t, s)

	for i := 1; i <= 3; i++ {
		st.attempt()
		if row := v2smSwitch(t, s, "run-late-reg", "research"); row.SwitchAttempts != 0 {
			t.Fatalf("attempt %d before registration counted: %+v", i, row)
		}
	}
	// The claw registered once, then dropped off.
	v2smMarkRegistered(t, s, "v2sm-late-reg", "offline")
	var gen int64
	for i := 4; i < 3+v2smCap; i++ {
		st.attempt()
		row := v2smSwitch(t, s, "run-late-reg", "research")
		if row.Status != string(workflowv2.EffectRetryableFailed) || row.SwitchAttempts != i-3 {
			t.Fatalf("attempt %d: %+v, want retryable_failed with switch_attempts %d", i, row, i-3)
		}
		gen = smRow(t, s, "v2sm-late-reg").Gen
	}
	st.attempt() // attempt 15: the 12th counted one
	v2smAssertUnreachableFallback(t, s, st, "v2sm-late-reg", "run-late-reg", gen)
}

// T-B4.14: a registered claw whose gateway never gets ready (transient acks,
// status starting) still reaches the cap.
func TestSessionModelSwitchRegisteredStartingTransientReachesCap(t *testing.T) {
	s, ts := smServer(t, nil)
	smInsertClaw(t, s, "v2sm-transient", smClawOpts{})
	b := v2smConnect(t, s, ts, "v2sm-transient", true, smTransient)
	if _, err := s.db.Exec(`UPDATE claws SET status='starting' WHERE id=?`, "v2sm-transient"); err != nil {
		t.Fatal(err)
	}
	v2smRun(t, s, "run-transient", "v2sm-transient", v2smWorkflowYAML)
	st := newV2smStepper(t, s)

	var gen int64
	for i := 1; i < v2smCap; i++ {
		st.attempt()
		row := v2smSwitch(t, s, "run-transient", "research")
		if row.Status != string(workflowv2.EffectRetryableFailed) || row.SwitchAttempts != i {
			t.Fatalf("attempt %d: %+v", i, row)
		}
		gen = smRow(t, s, "v2sm-transient").Gen
	}
	st.attempt()
	v2smAssertUnreachableFallback(t, s, st, "v2sm-transient", "run-transient", gen)
	frames := b.sessionModels()
	if len(frames) != v2smCap+1 || frames[len(frames)-1].Model != nil {
		t.Fatalf("frames = %d (last %+v), want %d switches and one reset", len(frames), frames[len(frames)-1], v2smCap)
	}
}

// A desired_model write that fails dispatched nothing: the attempt retries
// uncounted and never reaches the cap's claw_unreachable fallback, even when
// the claw already has a generation from an earlier switch.
func TestSessionModelSwitchStoreFailureRetriesWithoutCounting(t *testing.T) {
	s, _ := smServer(t, nil)
	const clawID = "v2sm-store-fail"
	smInsertClaw(t, s, clawID, smClawOpts{Desired: smHaikuModel, Gen: 500, Applied: smHaikuModel})
	v2smMarkRegistered(t, s, clawID, "offline")
	v2smRun(t, s, "run-store-fail", clawID, v2smWorkflowYAML)
	if _, err := s.db.Exec(`CREATE TRIGGER v2sm_block_desired BEFORE UPDATE OF desired_model ON claws
		WHEN NEW.desired_model <> 'default' BEGIN SELECT RAISE(ABORT, 'desired model write blocked'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE workflow_v2_effects SET switch_attempts=11 WHERE run_id=? AND definition_path=?`,
		"run-store-fail", "states.research.model"); err != nil {
		t.Fatal(err)
	}
	st := newV2smStepper(t, s)

	req := st.attempt()
	if req.Status != workflowv2.EffectRetryableFailed || !req.UndoSwitchAttempt {
		t.Fatalf("completion = %+v, want an uncounted retry", req)
	}
	row := v2smSwitch(t, s, "run-store-fail", "research")
	if row.Status != string(workflowv2.EffectRetryableFailed) || row.SwitchAttempts != 11 {
		t.Fatalf("switch after a failed store = %+v, want retryable_failed with switch_attempts 11", row)
	}
	if claw := smRow(t, s, clawID); claw.Desired != smHaikuModel || claw.Gen != 500 || claw.Fallback != "" {
		t.Fatalf("claw after a failed store = %+v, want it untouched", claw)
	}
	if falls := smEventsWithStatus(t, s, clawID, stageModelStatusFallback); len(falls) != 0 {
		t.Fatalf("failed store fell back: %+v", falls)
	}
}

// T-B4.15: a lock-wait expiry retries without consuming the cap.
func TestSessionModelSwitchLockTimeoutRetriesWithoutCounting(t *testing.T) {
	s, ts := smServer(t, nil)
	smInsertClaw(t, s, "v2sm-locked", smClawOpts{})
	v2smConnect(t, s, ts, "v2sm-locked", true, smApply)
	v2smRun(t, s, "run-locked", "v2sm-locked", v2smWorkflowYAML)
	st := newV2smStepper(t, s)

	unlock, ok := s.lockStageModel(context.Background(), "v2sm-locked")
	if !ok {
		t.Fatal("take the stage model lock")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	req := st.run(ctx, st.claimSwitch())
	cancel()
	if req.Status != workflowv2.EffectRetryableFailed || !req.UndoSwitchAttempt || !strings.Contains(req.Error, stageModelReasonLockTimeout) {
		t.Fatalf("lock timeout completion = %+v", req)
	}
	if err := st.store.CompleteEffect(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	row := v2smSwitch(t, s, "run-locked", "research")
	v2smAssertRetry(t, row)
	if row.SwitchAttempts != 0 {
		t.Fatalf("switch_attempts = %d, want 0 after a lock timeout", row.SwitchAttempts)
	}
	evs := smEventsWithStatus(t, s, "v2sm-locked", stageModelStatusUnconfirmed)
	if len(evs) != 1 || evs[0].str("fallback_reason") != stageModelReasonLockTimeout {
		t.Fatalf("unconfirmed events = %+v", evs)
	}
	if falls := smEventsWithStatus(t, s, "v2sm-locked", stageModelStatusFallback); len(falls) != 0 {
		t.Fatalf("lock timeout fell back: %+v", falls)
	}
	if next := st.claim(); next != nil {
		t.Fatalf("claimed %s while the switch awaits its retry", next.Effect.Kind)
	}

	unlock()
	st.advance(workflowV2EffectRetry)
	st.attempt()
	row = v2smSwitch(t, s, "run-locked", "research")
	v2smAssertReceipt(t, row, stageModelStatusApplied, smOpenAIModel, smOpenAIModel, "", false)
	if row.SwitchAttempts != 1 {
		t.Fatalf("switch_attempts = %d, want 1", row.SwitchAttempts)
	}
}

// T-B4.10, T-B4.11, T-B4.13: each entry's switch is acked before the entry's
// agent.task is claimed; a state without model resets to the default.
func TestWorkflowV2SwitchBeforeAgentTask(t *testing.T) {
	s, ts := smServer(t, nil)
	smInsertClaw(t, s, "v2sm-order", smClawOpts{})
	b := v2smConnect(t, s, ts, "v2sm-order", true, smApply)
	v2smRun(t, s, "run-order", "v2sm-order", v2smWorkflowYAML)

	v2smDrain(t, s)
	v2smSettled(t, s, "run-order", "research")
	v2smDrain(t, s)
	v2smEvent(t, s, "run-order", v2smTaskCompleted("research-done", 1))
	v2smDrain(t, s)
	v2smAssertReceipt(t, v2smSettled(t, s, "run-order", "implement"),
		stageModelStatusApplied, smHaikuModel, smHaikuModel, "", false)
	v2smDrain(t, s)
	if task := v2smEffect(t, s, "run-order", "transitions.researched.effects[0]"); task.AttemptCount == 0 {
		t.Fatal("transition agent.task not claimed after the implement switch")
	}

	// Entering review (no model): the bridge delays the reset ack.
	b.setReply(smWithhold)
	v2smEvent(t, s, "run-order", workflowv2.EventInput{ID: "implemented", Kind: "custom.implemented", Producer: workflowv2.ProducerCustom})
	v2smDrain(t, s)
	reset := b.waitSessionModels(3)[2]
	if reset.Model != nil || reset.StageID != "review" {
		t.Fatalf("review frame = %+v, want model:null for review", reset)
	}
	v2smDrain(t, s)
	if task := v2smEffect(t, s, "run-order", "states.review.on_enter.effects[0]"); task.AttemptCount != 0 {
		t.Fatal("review agent.task claimed before the reset ack")
	}
	b.sendAck(*smApply(reset))
	v2smAssertReceipt(t, v2smSettled(t, s, "run-order", "review"),
		stageModelStatusApplied, stageModelDefault, stageModelDefault, "", false)
	v2smDrain(t, s)
	if task := v2smEffect(t, s, "run-order", "states.review.on_enter.effects[0]"); task.AttemptCount == 0 {
		t.Fatal("review agent.task not claimed after the reset ack")
	}
	if seq := b.sequence(); len(seq) != 3 || seq[0] != "model:"+smOpenAIModel || seq[1] != "model:"+smHaikuModel || seq[2] != "model:null" {
		t.Fatalf("frames = %v", seq)
	}
}
