package workflowv2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	typesv2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
	"github.com/google/uuid"
)

// DeliveryTarget is a currently owned, hub-verified delivery subject that an
// external adapter may reconcile. Repository identity always originates from
// the pinned workspace and the verified delivery row, never from chat text.
type DeliveryTarget struct {
	RunID          string
	AttemptID      string
	PRID           string
	RepositoryName string
	Repository     string
	Number         int
	URL            string
	HeadSHA        string
	HeadObservedAt time.Time
	State          string
	Draft          bool
	WorkspaceYAML  string
	WorkflowYAML   string
}

// ActiveDeliveryTargets finds active or suspended V2 runs owning a verified PR.
// A PR may belong to more than one run, so callers must reconcile every target.
func (s *Store) ActiveDeliveryTargets(ctx context.Context, repository string, number int) ([]DeliveryTarget, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("workflow v2 store is not configured")
	}
	repository = strings.TrimSpace(repository)
	if repository == "" || number <= 0 {
		return nil, fmt.Errorf("repository and positive pull request number are required")
	}
	// GitHub owner/repo names are case-insensitive; delivery rows store the
	// workspace spelling, which may differ from the webhook's.
	rows, err := s.db.QueryContext(ctx, `SELECT r.id,r.current_attempt_id,p.id,p.repository_name,p.repository,
		p.pr_number,p.url,p.current_head_sha,p.state,p.draft,r.workspace_yaml,r.workflow_yaml,
		COALESCE((SELECT h.observed_at FROM workflow_v2_delivery_heads h WHERE h.pr_id=p.id
			ORDER BY h.generation DESC LIMIT 1),p.verified_at)
		FROM workflow_v2_delivery_prs p JOIN workflow_v2_runs r ON r.id=p.run_id
		JOIN workflow_v2_attempts a ON a.id=r.current_attempt_id
		WHERE p.repository=? COLLATE NOCASE AND p.pr_number=? AND p.active=1 AND p.registered_only=0 AND r.status IN ('active','suspended')
		AND a.status='active' ORDER BY r.id`, repository, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDeliveryTargets(rows)
}

// ActiveDeliveryTargetsByHead resolves check webhooks that omit pull request
// numbers (notably fork PRs). The SHA was independently verified when the
// delivery manifest was accepted, so it remains a trusted subject lookup key.
func (s *Store) ActiveDeliveryTargetsByHead(ctx context.Context, headSHA string) ([]DeliveryTarget, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("workflow v2 store is not configured")
	}
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return nil, fmt.Errorf("pull request head SHA is required")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT r.id,r.current_attempt_id,p.id,p.repository_name,p.repository,
		p.pr_number,p.url,p.current_head_sha,p.state,p.draft,r.workspace_yaml,r.workflow_yaml,
		COALESCE((SELECT h.observed_at FROM workflow_v2_delivery_heads h WHERE h.pr_id=p.id
			ORDER BY h.generation DESC LIMIT 1),p.verified_at)
		FROM workflow_v2_delivery_prs p JOIN workflow_v2_runs r ON r.id=p.run_id
		JOIN workflow_v2_attempts a ON a.id=r.current_attempt_id
		WHERE p.current_head_sha=? AND p.active=1 AND p.registered_only=0 AND r.status IN ('active','suspended') AND a.status='active'
		ORDER BY r.id,p.repository,p.pr_number`, headSHA)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDeliveryTargets(rows)
}

// ActiveDeliveryTargetsAll returns every currently owned V2 delivery subject
// for periodic provider reconciliation, including suspended runs.
func (s *Store) ActiveDeliveryTargetsAll(ctx context.Context) ([]DeliveryTarget, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("workflow v2 store is not configured")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT r.id,r.current_attempt_id,p.id,p.repository_name,p.repository,
		p.pr_number,p.url,p.current_head_sha,p.state,p.draft,r.workspace_yaml,r.workflow_yaml,
		COALESCE((SELECT h.observed_at FROM workflow_v2_delivery_heads h WHERE h.pr_id=p.id
			ORDER BY h.generation DESC LIMIT 1),p.verified_at)
		FROM workflow_v2_delivery_prs p JOIN workflow_v2_runs r ON r.id=p.run_id
		JOIN workflow_v2_attempts a ON a.id=r.current_attempt_id
		WHERE p.active=1 AND p.registered_only=0 AND r.status IN ('active','suspended') AND a.status='active'
		ORDER BY r.updated_at,p.repository,p.pr_number,r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDeliveryTargets(rows)
}

func scanDeliveryTargets(rows *sql.Rows) ([]DeliveryTarget, error) {
	var targets []DeliveryTarget
	for rows.Next() {
		var target DeliveryTarget
		var headObservedAt int64
		if err := rows.Scan(&target.RunID, &target.AttemptID, &target.PRID, &target.RepositoryName,
			&target.Repository, &target.Number, &target.URL, &target.HeadSHA, &target.State, &target.Draft,
			&target.WorkspaceYAML, &target.WorkflowYAML, &headObservedAt); err != nil {
			return nil, err
		}
		target.HeadObservedAt = time.UnixMilli(headObservedAt).UTC()
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

// mergeabilityDeferKey names the deferred-replay subject of a PR's
// mergeability observation; the latest observation per PR wins.
func mergeabilityDeferKey(prID string) string {
	return "mergeability:" + prID
}

// mergeabilityUpdatedDeferKey names the subject of a queued
// pull_request.mergeability_updated, kept apart so it cannot supersede a
// queued conflicted, behind or mergeable transition.
func mergeabilityUpdatedDeferKey(prID string) string {
	return mergeabilityDeferKey(prID) + ":updated"
}

// pullRequestDeferKey names the deferred-replay subject of a PR observation.
// Lifecycle kinds (merged, closed, verified_open) share one subject so the
// latest lifecycle state wins. A head change and an edit are distinct facts:
// an edit must not supersede a queued head change.
func pullRequestDeferKey(prID, kind string) string {
	switch kind {
	case "pull_request.head_changed", "pull_request.updated":
		return "pull_request:" + prID + ":" + kind
	default:
		return "pull_request:" + prID
	}
}

// reviewFeedbackDeferKey names the deferred-replay subject of review feedback
// on one PR: feedback left on one PR must not supersede feedback on another,
// and a head move on one PR must not drop another PR's feedback.
func reviewFeedbackDeferKey(prID, kind string) string {
	return kind + ":" + prID
}

// clearStaleDeferredEvents drops observations a suspended run queued for a PR
// that no longer describe it once its head or state moved, whichever path
// (reconciler or delivery resubmission) recorded the move. Observations of the
// old head or of an open PR must not replay; CI and review policy results
// aggregate head-bound evidence that was just superseded, and the delivery
// policy result aggregates those and every PR's state. Every caller republishes
// the delivery policy once its move commits (a resubmission does so after its
// recovery replay); the policy revision hashes each PR's head generation and
// state, so the republication always replaces what this clear dropped,
// including a result queued after another PR's earlier move. Review feedback is
// bound to the head it was left on, and the live path rejects it for a stale
// head. A queued lifecycle observation (closed, merged, verified_open) no
// longer describes the PR once its state moved, even when the newer
// observation is not a lifecycle kind (a reopen seen only through a later
// push); a lifecycle event is re-queued by ApplyEvent afterwards. Clause
// effects a replay parked for a dropped subject were planned from the same
// superseded evidence, so they are cancelled with it.
func clearStaleDeferredEvents(ctx context.Context, tx *sql.Tx, runID, prID string, headChanged, stateChanged, open bool,
	now time.Time) error {
	var stale []string
	if headChanged || !open {
		stale = append(stale, mergeabilityDeferKey(prID), mergeabilityUpdatedDeferKey(prID),
			pullRequestDeferKey(prID, "pull_request.updated"))
	}
	if headChanged {
		stale = append(stale, "ci.policy.evaluated", "review.policy.evaluated",
			reviewFeedbackDeferKey(prID, "review.feedback.received"),
			reviewFeedbackDeferKey(prID, "review.feedback.reconciled"))
	}
	if !open {
		stale = append(stale, pullRequestDeferKey(prID, "pull_request.head_changed"))
	}
	if stateChanged {
		stale = append(stale, pullRequestDeferKey(prID, ""))
	}
	if headChanged || stateChanged {
		stale = append(stale, "workflow.delivery.evaluated")
	}
	for _, key := range stale {
		if err := invalidateDeferredSubject(ctx, tx, runID, key, now); err != nil {
			return err
		}
	}
	return nil
}

// ReconcilePullRequest applies a trusted source-control observation to one
// existing delivery subject, invalidates old-head evidence, emits a typed
// workflow event, and then recomputes aggregate delivery policy.
func (s *Store) ReconcilePullRequest(ctx context.Context, target DeliveryTarget, eventID, eventKind string,
	verified typesv2.VerifiedPullRequest) (EventResult, error) {
	if s == nil || s.db == nil {
		return EventResult{}, fmt.Errorf("workflow v2 store is not configured")
	}
	if target.RunID == "" || target.AttemptID == "" || target.PRID == "" {
		return EventResult{}, fmt.Errorf("delivery target run, attempt, and pull request are required")
	}
	if !strings.HasPrefix(eventKind, "pull_request.") {
		return EventResult{}, fmt.Errorf("source-control reconciliation event %q must use pull_request namespace", eventKind)
	}
	workspace, err := typesv2.ParseAndValidateWorkspace([]byte(target.WorkspaceYAML))
	if err != nil {
		return EventResult{}, fmt.Errorf("load pinned workspace: %w", err)
	}
	if err := validateVerifiedPullRequest(workspace.Workspace, typesv2.PullRequestClaim{URL: target.URL}, verified); err != nil {
		return EventResult{}, err
	}
	if verified.Repository != target.Repository || verified.Number != target.Number || verified.RepositoryName != target.RepositoryName {
		return EventResult{}, fmt.Errorf("reconciled pull request does not match owned delivery target")
	}
	if strings.TrimSpace(eventID) == "" {
		eventID = uuid.NewString()
	}
	observed := verified.Provenance.ObservedAt.UTC()
	if observed.IsZero() {
		observed = s.now().UTC()
	}
	event, err := s.applyEventWithMutation(ctx, target.RunID, EventInput{
		ID: eventID, MessageID: eventID, Kind: eventKind, AttemptID: target.AttemptID,
		Producer: ProducerSourceControl, Provenance: verified.Provenance, observation: true,
		deferKey: pullRequestDeferKey(target.PRID, eventKind),
	}, func(ctx context.Context, tx *sql.Tx, input *EventInput) error {
		var currentHead string
		var currentState, mergeableHead, baseSHA, mergeableState string
		if err := tx.QueryRowContext(ctx, `SELECT current_head_sha,state,mergeable_head_sha,base_sha,mergeable_state FROM workflow_v2_delivery_prs
			WHERE id=? AND run_id=? AND repository=? AND pr_number=? AND active=1 AND registered_only=0`, target.PRID,
			target.RunID, target.Repository, target.Number).Scan(&currentHead, &currentState, &mergeableHead, &baseSHA, &mergeableState); err != nil {
			return err
		}
		if currentHead != target.HeadSHA || currentState != target.State {
			return fmt.Errorf("verified delivery changed while reconciling")
		}
		provenanceJSON, err := marshalObject(verified.Provenance)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE workflow_v2_delivery_prs SET url=?,source_branch=?,base_branch=?,
			current_head_sha=?,state=?,draft=?,provenance_json=?,verified_at=?,updated_at=?
			WHERE id=? AND run_id=? AND active=1 AND registered_only=0`, verified.URL, verified.SourceBranch, verified.BaseBranch,
			verified.HeadSHA, verified.State, verified.Draft, provenanceJSON, verified.VerifiedAt.UnixMilli(), observed.UnixMilli(),
			target.PRID, target.RunID)
		if err != nil {
			return err
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			return fmt.Errorf("verified delivery changed while reconciling")
		}
		if currentHead != verified.HeadSHA {
			var generation int
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(generation),0)+1 FROM workflow_v2_delivery_heads
				WHERE pr_id=?`, target.PRID).Scan(&generation); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_v2_delivery_heads(id,pr_id,head_sha,generation,observed_at)
				VALUES(?,?,?,?,?)`, uuid.NewString(), target.PRID, verified.HeadSHA, generation, observed.UnixMilli()); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE workflow_v2_evidence SET superseded_at=?
				WHERE run_id=? AND pr_id=? AND superseded_at=0`, observed.UnixMilli(), target.RunID, target.PRID); err != nil {
				return err
			}
		}
		if err := clearStaleDeferredEvents(ctx, tx, target.RunID, target.PRID,
			currentHead != verified.HeadSHA, currentState != verified.State, verified.State == "open", s.now().UTC()); err != nil {
			return err
		}
		summary, err := deliveryFactsFrom(ctx, tx, target.RunID)
		if err != nil {
			return err
		}
		// A head move supersedes the PR's evidence, so the CI and review
		// statuses are refreshed with the move, as on a delivery submission.
		policy, err := evaluateDeliveryPolicy(ctx, tx, target.RunID)
		if err != nil {
			return err
		}
		if input.ownedFacts, err = policyStatusFacts(target.WorkflowYAML, policy); err != nil {
			return err
		}
		if mergeableHead != verified.HeadSHA {
			baseSHA, mergeableState = "", ""
		}
		pullRequest := map[string]interface{}{
			"id": target.PRID, "repository": verified.Repository, "number": verified.Number,
			"url": verified.URL, "head_sha": verified.HeadSHA, "state": verified.State,
			"previous_head_sha": currentHead, "previous_state": currentState,
			"head_changed": currentHead != verified.HeadSHA,
			"base_sha":     baseSHA, "mergeable_state": mergeableState,
		}
		input.Payload = map[string]interface{}{"pull_request": pullRequest, "delivery": summary}
		input.Facts = map[string]interface{}{
			"pull_request.id": target.PRID, "pull_request.repository": verified.Repository,
			"pull_request.number": verified.Number, "pull_request.url": verified.URL,
			"pull_request.head_sha": verified.HeadSHA, "pull_request.state": verified.State,
			"pull_request.head_changed": currentHead != verified.HeadSHA,
			"pull_request.base_sha":     baseSHA, "pull_request.mergeable_state": mergeableState,
			"delivery.count": summary["count"], "delivery.open": summary["open"],
			"delivery.merged": summary["merged"], "delivery.all_merged": summary["all_merged"],
			"delivery.any_conflicted": summary["any_conflicted"], "delivery.any_behind": summary["any_behind"],
		}
		return nil
	})
	if err != nil {
		return EventResult{}, err
	}
	if event.Disposition == typesv2.DispositionAccepted {
		if _, err := s.evaluateAndPublishDeliveryPolicy(ctx, target.RunID, target.AttemptID, "", observed); err != nil {
			return EventResult{}, err
		}
	}
	return event, nil
}

// ApplyReviewFeedback records a typed, trusted review event and current fact.
// Workflows may use this event to transition back to build and include the fact
// in the resulting agent task; no conversation row participates.
func (s *Store) ApplyReviewFeedback(ctx context.Context, target DeliveryTarget, eventID string,
	feedback map[string]interface{}, provenance typesv2.EvidenceProvenance) (EventResult, error) {
	return s.applyReviewFeedbackEvent(ctx, target, eventID, "review.feedback.received", feedback, provenance)
}

// ReconcileReviewFeedback converges edits to an existing provider feedback
// object without emitting review.feedback.received twice. The stable received
// event controls workflow execution; a content revision is an auditable but
// distinct reconciliation event that only refreshes the protected typed fact.
func (s *Store) ReconcileReviewFeedback(ctx context.Context, target DeliveryTarget, eventID string,
	feedback map[string]interface{}, provenance typesv2.EvidenceProvenance) (EventResult, error) {
	received, err := s.ApplyReviewFeedback(ctx, target, eventID, feedback, provenance)
	if err != nil || received.Disposition != typesv2.DispositionDuplicate {
		return received, err
	}
	recorded, found, err := recordedReviewFeedback(ctx, s.db, target.RunID, target.PRID, feedback["kind"], provenance.ExternalID)
	if err != nil || !found || recorded.provenance.ObservedAt.After(provenance.ObservedAt) {
		return received, err
	}
	encoded, err := json.Marshal(feedback)
	if err != nil {
		return EventResult{}, err
	}
	recordedJSON, err := json.Marshal(recorded.feedback)
	if err != nil || bytes.Equal(recordedJSON, encoded) {
		return received, err
	}
	digest := sha256.Sum256(encoded)
	revisionID := eventID + ":revision:" + hex.EncodeToString(digest[:])
	return s.applyReviewFeedbackEvent(ctx, target, revisionID, "review.feedback.reconciled", feedback, provenance)
}

type recordedFeedback struct {
	feedback   map[string]interface{}
	provenance typesv2.EvidenceProvenance
}

// recordedReviewFeedback returns the latest content recorded for a provider
// feedback object on one PR. The run-global review.feedback fact cannot
// identify it: feedback on a sibling PR replaces that fact. Replayed events
// carry the feedback they replayed, which is at least as recent as the
// observation it was refreshed from.
func recordedReviewFeedback(ctx context.Context, queryer policyQueryer, runID, prID string, kind interface{},
	externalID string) (recordedFeedback, bool, error) {
	if prID == "" || externalID == "" {
		return recordedFeedback{}, false, nil
	}
	rows, err := queryer.QueryContext(ctx, `SELECT provenance_json,json_extract(payload_json,'$.review.feedback')
		FROM workflow_v2_events WHERE run_id=? AND disposition='accepted'
		AND kind IN ('review.feedback.received','review.feedback.reconciled')
		AND json_extract(payload_json,'$.review.pull_request_id')=?
		AND json_type(payload_json,'$.review.feedback')='object' ORDER BY rowid DESC`, runID, prID)
	if err != nil {
		return recordedFeedback{}, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var provenanceJSON, valueJSON string
		if err := rows.Scan(&provenanceJSON, &valueJSON); err != nil {
			return recordedFeedback{}, false, err
		}
		var record recordedFeedback
		if err := json.Unmarshal([]byte(provenanceJSON), &record.provenance); err != nil {
			return recordedFeedback{}, false, fmt.Errorf("decode recorded review feedback provenance: %w", err)
		}
		if err := json.Unmarshal([]byte(valueJSON), &record.feedback); err != nil {
			return recordedFeedback{}, false, fmt.Errorf("decode recorded review feedback: %w", err)
		}
		recordedID := record.provenance.ExternalID
		if record.feedback["kind"] == kind && (reviewFeedbackExternalIDsMatch(recordedID, externalID) ||
			reviewFeedbackExternalIDsMatch(externalID, recordedID)) {
			return record, true, rows.Err()
		}
	}
	return recordedFeedback{}, false, rows.Err()
}

func reviewFeedbackExternalIDsMatch(current, incoming string) bool {
	return current == incoming || (current != "" && strings.HasSuffix(incoming, ":"+current))
}

func (s *Store) applyReviewFeedbackEvent(ctx context.Context, target DeliveryTarget, eventID, eventKind string,
	feedback map[string]interface{}, provenance typesv2.EvidenceProvenance) (EventResult, error) {
	if target.RunID == "" || target.AttemptID == "" || target.PRID == "" || target.HeadSHA == "" {
		return EventResult{}, fmt.Errorf("review feedback requires an owned delivery target")
	}
	if strings.TrimSpace(eventID) == "" {
		eventID = uuid.NewString()
	}
	return s.applyEventWithMutation(ctx, target.RunID, EventInput{
		ID: eventID, MessageID: eventID, Kind: eventKind, AttemptID: target.AttemptID,
		Producer: ProducerReview, Provenance: provenance, observation: true,
		deferKey: reviewFeedbackDeferKey(target.PRID, eventKind),
	}, func(ctx context.Context, tx *sql.Tx, input *EventInput) error {
		// A revision of feedback the fact no longer names (feedback on a
		// sibling PR replaced it) is still recorded, so a replay of the queued
		// feedback refreshes from it, but it does not take the fact back from
		// newer feedback.
		writeFact := true
		var currentProvenance string
		err := tx.QueryRowContext(ctx, `SELECT provenance_json FROM workflow_v2_facts
			WHERE run_id=? AND fact_key='review.feedback'`, target.RunID).Scan(&currentProvenance)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			var current typesv2.EvidenceProvenance
			if err := json.Unmarshal([]byte(currentProvenance), &current); err != nil {
				return fmt.Errorf("decode current review feedback provenance: %w", err)
			}
			if current.ObservedAt.After(provenance.ObservedAt) {
				if eventKind != "review.feedback.reconciled" {
					return fmt.Errorf("review feedback observation is older than the current fact")
				}
				writeFact = false
			}
		}
		if eventKind == "review.feedback.reconciled" {
			recorded, found, err := recordedReviewFeedback(ctx, tx, target.RunID, target.PRID, feedback["kind"], provenance.ExternalID)
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("review feedback object changed while reconciling")
			}
			if recorded.provenance.ObservedAt.After(provenance.ObservedAt) {
				return fmt.Errorf("review feedback observation is older than the recorded feedback")
			}
		}
		var headSHA string
		if err := tx.QueryRowContext(ctx, `SELECT current_head_sha FROM workflow_v2_delivery_prs
			WHERE id=? AND run_id=? AND repository=? AND pr_number=? AND active=1 AND registered_only=0`, target.PRID,
			target.RunID, target.Repository, target.Number).Scan(&headSHA); err != nil {
			return fmt.Errorf("load review delivery target: %w", err)
		}
		if headSHA != target.HeadSHA {
			return fmt.Errorf("review feedback head %s is stale; current head is %s", target.HeadSHA, headSHA)
		}
		input.Payload = map[string]interface{}{"review": map[string]interface{}{
			"feedback": feedback, "pull_request_id": target.PRID, "head_sha": headSHA,
		}}
		if writeFact {
			input.Facts = map[string]interface{}{"review.feedback": feedback}
		}
		return nil
	})
}
