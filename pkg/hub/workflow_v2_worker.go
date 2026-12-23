package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/hub/workflowv2"
	typesv2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
	"github.com/google/uuid"
)

const (
	workflowV2EffectLease        = time.Minute
	workflowV2EffectRetry        = 5 * time.Second
	workflowV2TaskHeartbeat      = 2 * time.Minute
	workflowV2TaskDeadline       = 2 * time.Hour
	workflowV2EffectPoll         = 250 * time.Millisecond
	workflowV2TaskExpirationPoll = 30 * time.Second
	// workflowV2SessionModelSwitchBudget bounds one session model switch
	// attempt, leaving 10 s of its lease to record the outcome.
	workflowV2SessionModelSwitchBudget = workflowV2EffectLease - 10*time.Second
)

// stageModelMaxAttempts is the number of counted switch attempts (dispatched
// to a claw that had registered at least once) after which a still-deferred
// v2 switch falls back to the default model (B-D11).
const stageModelMaxAttempts = 12

func (s *Server) runWorkflowV2Worker(ctx context.Context) {
	worker := "hub-workflow-v2-" + uuid.NewString()
	effectTicker := time.NewTicker(workflowV2EffectPoll)
	expirationTicker := time.NewTicker(workflowV2TaskExpirationPoll)
	defer effectTicker.Stop()
	defer expirationTicker.Stop()
	for {
		if err := s.drainWorkflowV2Effects(ctx, worker); err != nil && ctx.Err() == nil {
			log.Printf("[workflow-v2] effect worker: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-expirationTicker.C:
			if _, err := s.workflowV2Store().ExpireAgentTasks(ctx); err != nil && ctx.Err() == nil {
				log.Printf("[workflow-v2] expire agent tasks: %v", err)
			}
		case <-effectTicker.C:
		}
	}
}

func (s *Server) drainWorkflowV2Effects(ctx context.Context, worker string) error {
	store := s.workflowV2Store()
	for i := 0; i < 100 && ctx.Err() == nil; i++ {
		claim, err := store.ClaimEffect(ctx, worker, workflowV2EffectLease)
		if err != nil {
			return err
		}
		if claim == nil {
			return nil
		}
		if err := s.executeWorkflowV2Effect(ctx, store, worker, *claim); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *Server) executeWorkflowV2Effect(ctx context.Context, store *workflowv2.Store,
	worker string, claim workflowv2.EffectClaim) error {
	switch claim.Effect.Kind {
	case "agent.task":
		if _, err := store.MaterializeAgentTask(ctx, claim.Effect.ID, claim.AttemptID, worker,
			workflowV2TaskHeartbeat, workflowV2TaskDeadline); err == nil {
			return nil
		} else {
			return store.CompleteEffect(ctx, workflowv2.CompleteEffectRequest{
				EffectID: claim.Effect.ID, AttemptID: claim.AttemptID, Worker: worker,
				Status: workflowv2.EffectRetryableFailed, Error: err.Error(), RetryAfter: workflowV2EffectRetry,
			})
		}
	case typesv2.EffectSessionModelSwitch:
		// The switch can wait on the bridge for tens of seconds; the worker
		// moves on and the goroutine completes the still-leased effect.
		go s.runWorkflowV2SessionModelSwitch(ctx, store, worker, claim)
		return nil
	case typesv2.EffectExecRun, typesv2.EffectDependencyUpdate:
		_, err := store.MaterializeCommandTask(ctx, claim.Effect.ID, claim.AttemptID, worker)
		if err == nil {
			return nil
		}
		return store.CompleteEffect(ctx, workflowv2.CompleteEffectRequest{
			EffectID: claim.Effect.ID, AttemptID: claim.AttemptID, Worker: worker,
			Status: workflowv2.EffectPermanentFailed, Error: err.Error(),
		})
	default:
		err := fmt.Errorf("hub has no workflow v2 executor for effect kind %q", claim.Effect.Kind)
		return store.CompleteEffect(ctx, workflowv2.CompleteEffectRequest{
			EffectID: claim.Effect.ID, AttemptID: claim.AttemptID, Worker: worker,
			Status: workflowv2.EffectPermanentFailed, Error: err.Error(),
		})
	}
}

// runWorkflowV2SessionModelSwitch runs one leased session.model_switch attempt
// and records its outcome. A completion that fails (lease lost) is only
// logged: lease expiry re-queues the switch.
func (s *Server) runWorkflowV2SessionModelSwitch(parent context.Context, store *workflowv2.Store,
	worker string, claim workflowv2.EffectClaim) {
	ctx, cancel := context.WithTimeout(parent, workflowV2SessionModelSwitchBudget)
	req := s.workflowV2SessionModelSwitch(ctx, store, worker, claim)
	cancel()
	req.EffectID, req.AttemptID, req.Worker = claim.Effect.ID, claim.AttemptID, worker
	completeCtx, cancelComplete := context.WithTimeout(context.WithoutCancel(parent), workflowV2EffectLease-workflowV2SessionModelSwitchBudget)
	defer cancelComplete()
	if err := store.CompleteEffect(completeCtx, req); err != nil {
		log.Printf("[workflow-v2] complete session model switch %s: %v", shortID(claim.Effect.ID), err)
	}
}

// workflowV2SessionModelSwitch switches the session model of the claw that
// runs the effect's attempt (02 §7.3). Every outcome but a deferral or a lock
// timeout succeeds, so the entry's gate opens; a fallback has already waited
// for its reset ack.
func (s *Server) workflowV2SessionModelSwitch(ctx context.Context, store *workflowv2.Store, worker string,
	claim workflowv2.EffectClaim) workflowv2.CompleteEffectRequest {
	state, _ := claim.Effect.Payload["state"].(string)
	model, _ := claim.Effect.Payload["model"].(string)
	retry := func(reason string) workflowv2.CompleteEffectRequest {
		return workflowv2.CompleteEffectRequest{Status: workflowv2.EffectRetryableFailed, Error: reason,
			RetryAfter: workflowV2EffectRetry}
	}
	succeeded := func(status string) workflowv2.CompleteEffectRequest {
		return workflowv2.CompleteEffectRequest{Status: workflowv2.EffectSucceeded,
			Receipt: map[string]interface{}{"status": status}}
	}
	if claim.RunAttemptID == "" {
		return retry("run has no active attempt")
	}
	claw, err := s.workflowV2SwitchClaw(ctx, claim.RunAttemptID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return succeeded("claw_gone")
	case err != nil:
		return retry(fmt.Sprintf("resolve claw: %v", err))
	case !claw.stageModels:
		return succeeded("inactive")
	}

	// Only attempts against a claw that has registered at least once count
	// toward the cap: a run is created before its claw is provisioned.
	attempts, err := store.CountSessionModelSwitchAttempt(ctx, claim.Effect.ID, claim.AttemptID, worker, claw.registered)
	if err != nil {
		return retry(fmt.Sprintf("count session model switch attempt: %v", err))
	}

	// RunID makes a run that has left the effect's state answer superseded.
	out := s.applyStageModel(ctx, stageModelRequest{ClawID: claw.id, StageID: state, Model: model,
		RunID: claim.Effect.RunID, WaitReset: true, Attempt: claim.Effect.AttemptCount})
	// A deferral carries the generation it stored; without one (a failed
	// read or write) nothing was dispatched, so it retries uncounted.
	if out.Status == stageModelStatusDeferred && out.Generation == 0 {
		req := retry("session model switch not dispatched")
		req.UndoSwitchAttempt = claw.registered
		return req
	}
	if out.Status == stageModelStatusDeferred && attempts >= stageModelMaxAttempts {
		out = s.fallbackToDefault(ctx, fallbackInput{ClawID: claw.id, StageID: state,
			Origin: stageModelOriginStage, Requested: displayStageModel(model),
			Reason: stageModelReasonClawUnreachable, FaultGen: out.Generation, Wait: true})
	}
	switch out.Status {
	case stageModelStatusDeferred:
		return retry("claw unreachable; session model switch deferred")
	case stageModelStatusUnconfirmed:
		// The lock holder owns the claw's intent (lock_timeout): retry
		// without consuming the cap and without a fallback.
		req := retry("session model switch not confirmed: " + out.Reason)
		req.UndoSwitchAttempt = claw.registered
		return req
	}
	return workflowv2.CompleteEffectRequest{Status: workflowv2.EffectSucceeded,
		Receipt: s.workflowV2SwitchReceipt(claw.id, model, out)}
}

// workflowV2SwitchClawRow is the claw a session.model_switch attempt targets.
type workflowV2SwitchClawRow struct {
	id          string
	stageModels bool // claws.stage_models IS NOT NULL
	registered  bool // claws.last_seen set and non-zero: registered at least once
}

// workflowV2SwitchClaw resolves the claw of a run attempt; sql.ErrNoRows when
// the attempt has no claw or the claw row is missing or deleted.
func (s *Server) workflowV2SwitchClaw(ctx context.Context, runAttemptID string) (workflowV2SwitchClawRow, error) {
	var row workflowV2SwitchClawRow
	var status string
	var lastSeen sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT c.id, c.status, c.stage_models IS NOT NULL, c.last_seen
		FROM workflow_v2_attempts a JOIN claws c ON c.id = a.claw_id WHERE a.id = ?`, runAttemptID).Scan(
		&row.id, &status, &row.stageModels, &lastSeen)
	if err != nil {
		return row, err
	}
	if status == "deleted" {
		return row, sql.ErrNoRows
	}
	row.registered = lastSeen.Valid && !lastSeen.Time.IsZero()
	return row, nil
}

// workflowV2SwitchReceipt is the effect receipt of a succeeded switch. reset
// unconfirmed is recorded here only; the model_selected event states it in
// its error text.
func (s *Server) workflowV2SwitchReceipt(clawID, model string, out stageModelOutcome) map[string]interface{} {
	applied := displayStageModel(model)
	switch out.Status {
	case stageModelStatusFallback:
		applied = stageModelDefault
	case stageModelStatusUnchanged, stageModelStatusSuperseded:
		var current string
		_ = s.db.QueryRow(`SELECT applied_model FROM claws WHERE id=?`, clawID).Scan(&current)
		applied = displayStageModel(current)
	}
	return map[string]interface{}{
		"status":            out.Status,
		"requested_model":   displayStageModel(model),
		"applied_model":     applied,
		"fallback_reason":   out.Reason,
		"reset_unconfirmed": out.ResetUnconfirmed,
	}
}
