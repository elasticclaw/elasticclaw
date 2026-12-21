package workflowv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	typesv2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
	"github.com/google/uuid"
)

type EffectStatus string

const (
	EffectPlanned         EffectStatus = "planned"
	EffectRunning         EffectStatus = "running"
	EffectSucceeded       EffectStatus = "succeeded"
	EffectRetryableFailed EffectStatus = "retryable_failed"
	EffectPermanentFailed EffectStatus = "permanent_failed"
	EffectUnknown         EffectStatus = "unknown"
	EffectCancelled       EffectStatus = "cancelled"
)

type Effect struct {
	ID             string                 `json:"id"`
	RunID          string                 `json:"run_id"`
	EffectKey      string                 `json:"effect_key"`
	Kind           string                 `json:"kind"`
	Payload        map[string]interface{} `json:"payload"`
	Status         EffectStatus           `json:"status"`
	AttemptCount   int                    `json:"attempt_count"`
	LeaseOwner     string                 `json:"lease_owner,omitempty"`
	LeaseExpiresAt time.Time              `json:"lease_expires_at,omitempty"`
	NextAttemptAt  time.Time              `json:"next_attempt_at,omitempty"`
	LastError      string                 `json:"last_error,omitempty"`
}

type EffectClaim struct {
	Effect    Effect `json:"effect"`
	AttemptID string `json:"attempt_id"`
	// RunAttemptID is the run's current execution attempt at claim time
	// (workflow_v2_attempts.id; empty when the run has none).
	RunAttemptID string `json:"run_attempt_id,omitempty"`
}

// ClaimEffect leases one ready effect. Expired running effects are first moved
// to unknown and are deliberately not retried: a reconciler must determine
// whether the external side effect happened before it is safe to continue
// (session model switches, which are idempotent, are re-queued instead).
// The new attempt row is stamped with the run's current attempt at claim time
// so attempt-scoped histories attribute it even when it fails before task
// materialization. Effects that share their origin with a session.model_switch
// effect are not claimable until that switch succeeded, so an entry's work
// (agent.task included) runs on the state's session model. An effect whose
// entry's switch was superseded (the run left that state before the effect
// ran, e.g. carried forward during activation) runs in a later state, so it
// waits for the run's pending switch instead.
func (s *Store) ClaimEffect(ctx context.Context, worker string, lease time.Duration) (*EffectClaim, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("workflow v2 store is not configured")
	}
	worker = strings.TrimSpace(worker)
	if worker == "" {
		return nil, fmt.Errorf("worker is required")
	}
	if lease <= 0 {
		return nil, fmt.Errorf("lease duration must be positive")
	}
	now := s.now().UTC()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if err := expireEffectLeases(ctx, tx, now); err != nil {
		return nil, err
	}
	row := tx.QueryRowContext(ctx, `SELECT e.id,e.run_id,e.effect_key,e.kind,e.payload_json,e.status,e.attempt_count,e.next_attempt_at,e.last_error,r.current_attempt_id
		FROM workflow_v2_effects e JOIN workflow_v2_runs r ON r.id=e.run_id
		WHERE e.status IN ('planned','retryable_failed') AND e.postponed=0 AND e.next_attempt_at<=? AND r.status='active'
		AND (e.kind=? OR NOT EXISTS (SELECT 1 FROM workflow_v2_effects g WHERE g.run_id=e.run_id AND g.kind=? AND g.id<>e.id
			AND ((g.origin_id=e.origin_id AND g.status<>'succeeded')
				OR (g.status IN ('planned','running','retryable_failed','unknown') AND EXISTS (SELECT 1 FROM workflow_v2_effects s
					WHERE s.run_id=e.run_id AND s.origin_id=e.origin_id AND s.kind=? AND s.status='succeeded'
					AND json_extract(s.receipt_json,'$.status')='superseded')))))
		ORDER BY e.next_attempt_at,e.created_at,e.id LIMIT 1`, now.UnixMilli(),
		typesv2.EffectSessionModelSwitch, typesv2.EffectSessionModelSwitch, typesv2.EffectSessionModelSwitch)
	var effect Effect
	var payloadJSON string
	var status string
	var nextAttempt int64
	var runAttemptID string
	if err := row.Scan(&effect.ID, &effect.RunID, &effect.EffectKey, &effect.Kind, &payloadJSON,
		&status, &effect.AttemptCount, &nextAttempt, &effect.LastError, &runAttemptID); errors.Is(err, sql.ErrNoRows) {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(payloadJSON), &effect.Payload); err != nil {
		return nil, fmt.Errorf("decode effect %s payload: %w", effect.ID, err)
	}

	expires := now.Add(lease)
	result, err := tx.ExecContext(ctx, `UPDATE workflow_v2_effects SET status='running',attempt_count=attempt_count+1,
		lease_owner=?,lease_expires_at=?,updated_at=?
		WHERE id=? AND status=? AND attempt_count=? AND next_attempt_at<=?`,
		worker, expires.UnixMilli(), now.UnixMilli(), effect.ID, status, effect.AttemptCount, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if changed != 1 {
		return nil, nil
	}
	effect.Status = EffectRunning
	effect.AttemptCount++
	effect.LeaseOwner = worker
	effect.LeaseExpiresAt = expires
	if nextAttempt > 0 {
		effect.NextAttemptAt = time.UnixMilli(nextAttempt).UTC()
	}
	attemptID := uuid.NewString()
	// Stamp the claiming run attempt immediately so attempt-scoped histories
	// can attribute this effect attempt even if it fails before (or without)
	// task materialization.
	if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_v2_effect_attempts(
		id,effect_id,number,status,request_json,started_at,attempt_id) VALUES(?,?,?,?,?,?,?)`,
		attemptID, effect.ID, effect.AttemptCount, string(EffectRunning), payloadJSON, now.UnixMilli(), runAttemptID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &EffectClaim{Effect: effect, AttemptID: attemptID, RunAttemptID: runAttemptID}, nil
}

type CompleteEffectRequest struct {
	EffectID   string
	AttemptID  string
	Worker     string
	Status     EffectStatus
	Receipt    map[string]interface{}
	Error      string
	RetryAfter time.Duration
	// UndoSwitchAttempt takes back the switch_attempts increment of this
	// attempt in the completing transaction (a session model switch that
	// never reached the claw: its per-claw lock wait expired).
	UndoSwitchAttempt bool
}

type ResolveUnknownEffectRequest struct {
	EffectID   string
	Status     EffectStatus
	Receipt    map[string]interface{}
	Error      string
	RetryAfter time.Duration
}

// CompleteEffect records the durable outcome of the currently leased attempt.
func (s *Store) CompleteEffect(ctx context.Context, req CompleteEffectRequest) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("workflow v2 store is not configured")
	}
	switch req.Status {
	case EffectSucceeded, EffectRetryableFailed, EffectPermanentFailed, EffectUnknown, EffectCancelled:
	default:
		return fmt.Errorf("invalid effect completion status %q", req.Status)
	}
	if strings.TrimSpace(req.EffectID) == "" || strings.TrimSpace(req.AttemptID) == "" || strings.TrimSpace(req.Worker) == "" {
		return fmt.Errorf("effect id, attempt id, and worker are required")
	}
	receiptJSON, err := marshalObject(req.Receipt)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	nextAttempt := int64(0)
	if req.Status == EffectRetryableFailed {
		if req.RetryAfter < 0 {
			return fmt.Errorf("retry delay cannot be negative")
		}
		nextAttempt = now.Add(req.RetryAfter).UnixMilli()
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var attemptNumber int
	err = tx.QueryRowContext(ctx, `SELECT a.number FROM workflow_v2_effect_attempts a
		JOIN workflow_v2_effects e ON e.id=a.effect_id
		WHERE a.id=? AND a.effect_id=? AND a.status='running' AND e.status='running' AND e.lease_owner=? AND e.lease_expires_at>=?`,
		req.AttemptID, req.EffectID, req.Worker, now.UnixMilli()).Scan(&attemptNumber)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("effect attempt is not actively leased by worker")
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_v2_effect_attempts SET status=?,receipt_json=?,error=?,finished_at=?
		WHERE id=? AND effect_id=? AND number=?`, string(req.Status), receiptJSON, req.Error, now.UnixMilli(),
		req.AttemptID, req.EffectID, attemptNumber); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE workflow_v2_effects SET status=?,lease_owner='',lease_expires_at=0,
		next_attempt_at=?,receipt_json=?,last_error=?,updated_at=? WHERE id=? AND status='running' AND lease_owner=?`,
		string(req.Status), nextAttempt, receiptJSON, req.Error, now.UnixMilli(), req.EffectID, req.Worker)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("effect lease changed while completing attempt")
	}
	if req.UndoSwitchAttempt {
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_v2_effects SET switch_attempts=MAX(switch_attempts-1,0) WHERE id=?`,
			req.EffectID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ResolveUnknownEffect records the result of authoritative reconciliation
// after a worker lease expired. Retrying is opt-in so an uncertain external
// write can never be replayed merely because time passed.
func (s *Store) ResolveUnknownEffect(ctx context.Context, req ResolveUnknownEffectRequest) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("workflow v2 store is not configured")
	}
	switch req.Status {
	case EffectSucceeded, EffectRetryableFailed, EffectPermanentFailed, EffectCancelled:
	default:
		return fmt.Errorf("invalid reconciled effect status %q", req.Status)
	}
	if strings.TrimSpace(req.EffectID) == "" {
		return fmt.Errorf("effect id is required")
	}
	if req.RetryAfter < 0 {
		return fmt.Errorf("retry delay cannot be negative")
	}
	receiptJSON, err := marshalObject(req.Receipt)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	nextAttempt := int64(0)
	if req.Status == EffectRetryableFailed {
		nextAttempt = now.Add(req.RetryAfter).UnixMilli()
	}
	result, err := s.db.ExecContext(ctx, `UPDATE workflow_v2_effects SET status=?,next_attempt_at=?,
		receipt_json=?,last_error=?,updated_at=? WHERE id=? AND status='unknown'`,
		string(req.Status), nextAttempt, receiptJSON, req.Error, now.UnixMilli(), req.EffectID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("effect is not awaiting reconciliation")
	}
	return nil
}

// CountSessionModelSwitchAttempt returns the switch_attempts of a
// session.model_switch effect whose attempt the worker holds, incrementing it
// first when counted. The switch worker calls it before each dispatch, so a
// counted attempt that later loses its lease keeps its count.
func (s *Store) CountSessionModelSwitchAttempt(ctx context.Context, effectID, attemptID, worker string, counted bool) (int, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("workflow v2 store is not configured")
	}
	now := s.now().UTC()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var attempts int
	err = tx.QueryRowContext(ctx, `SELECT e.switch_attempts FROM workflow_v2_effects e
		JOIN workflow_v2_effect_attempts a ON a.effect_id=e.id
		WHERE e.id=? AND a.id=? AND a.status='running' AND e.status='running' AND e.kind=? AND e.lease_owner=? AND e.lease_expires_at>=?`,
		effectID, attemptID, typesv2.EffectSessionModelSwitch, worker, now.UnixMilli()).Scan(&attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("effect attempt is not actively leased by worker")
	}
	if err != nil {
		return 0, err
	}
	if counted {
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_v2_effects SET switch_attempts=switch_attempts+1 WHERE id=?`, effectID); err != nil {
			return 0, err
		}
		attempts++
	}
	return attempts, tx.Commit()
}

func expireEffectLeases(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_v2_effect_attempts SET status='unknown',
		error='worker lease expired; outcome requires reconciliation',finished_at=?
		WHERE status='running' AND effect_id IN (
			SELECT id FROM workflow_v2_effects WHERE status='running' AND lease_expires_at<?
		)`, now.UnixMilli(), now.UnixMilli()); err != nil {
		return err
	}
	// A session model switch is idempotent, so an expired one is retried at
	// once instead of awaiting reconciliation, which would close its gate for
	// good. Its switch_attempts count is kept.
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_v2_effects SET status='retryable_failed',lease_owner='',lease_expires_at=0,
		next_attempt_at=?,last_error='worker lease expired; session model switch will be retried',updated_at=?
		WHERE status='running' AND lease_expires_at<? AND kind=?`,
		now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), typesv2.EffectSessionModelSwitch); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE workflow_v2_effects SET status='unknown',lease_owner='',lease_expires_at=0,
		last_error='worker lease expired; outcome requires reconciliation',updated_at=?
		WHERE status='running' AND lease_expires_at<?`, now.UnixMilli(), now.UnixMilli())
	return err
}
