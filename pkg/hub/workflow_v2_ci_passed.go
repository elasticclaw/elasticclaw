package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"

	"github.com/elasticclaw/elasticclaw/pkg/hub/workflowv2"
)

// workflowV2Store returns a workflow v2 store whose delivery policy
// evaluations feed the pr_ci_passed lifecycle event. Every hub caller goes
// through it, so snapshot reconciles, webhook evidence, PR registration,
// adoption and head reconciles all reach the same hook.
func (s *Server) workflowV2Store() *workflowv2.Store {
	store := workflowv2.NewStore(s.db)
	store.SetDeliveryPolicyObserver(s.recordWorkflowV2CIPassedEvents)
	return store
}

// recordWorkflowV2CIPassedEvents writes a pr_ci_passed task-run event for each
// open, non-draft pull request whose delivery CI policy is satisfied on its
// current head. Errors are logged, never returned: notification bookkeeping
// must not fail evidence ingestion.
func (s *Server) recordWorkflowV2CIPassedEvents(ctx context.Context, workflowRunID string, result workflowv2.DeliveryPolicyResult) {
	var passed []workflowv2.DeliveryPolicyPullRequest
	for _, pr := range result.PullRequests {
		if pr.CIStatus == "satisfied" && pr.State == "open" && !pr.Draft && pr.HeadSHA != "" {
			passed = append(passed, pr)
		}
	}
	if len(passed) == 0 {
		return
	}
	var tenantID, runID string
	err := s.db.QueryRowContext(ctx, `SELECT t.tenant_id, t.id FROM workflow_v2_runs r
		JOIN task_runs t ON t.id = r.task_run_id WHERE r.id=?`, workflowRunID).Scan(&tenantID, &runID)
	if errors.Is(err, sql.ErrNoRows) {
		return // no task run to attach the event to
	}
	if err != nil {
		log.Printf("[workflow-v2 ci] find task run for run %s: %v", workflowRunID, err)
		return
	}
	for _, pr := range passed {
		if err := s.recordWorkflowV2CIPassedEvent(ctx, tenantID, runID, pr); err != nil {
			log.Printf("[workflow-v2 ci] record CI passed for run %s PR %s#%d: %v", workflowRunID, pr.Repository, pr.Number, err)
		}
	}
}

// recordWorkflowV2CIPassedEvent claims pr_ci_passed once per tenant for a PR
// head, across task runs: a cron run that adopts an open PR whose head did not
// move must not announce it again, while a new head that passes does.
func (s *Server) recordWorkflowV2CIPassedEvent(ctx context.Context, tenantID, runID string, pr workflowv2.DeliveryPolicyPullRequest) error {
	label := fmt.Sprintf("%s#%d", pr.Repository, pr.Number)
	key := "pr_ci_passed:" + sanitizeTaskRunEventKey(label) + ":" + sanitizeTaskRunEventKey(pr.HeadSHA)
	// Every reconcile pass re-evaluates every open delivery, so the common case
	// is an event that already exists: answer it without a write transaction.
	if claimed, err := workflowV2CIPassedClaimed(ctx, s.db, tenantID, key); err != nil || claimed {
		return err
	}
	// The task run's own PR row may already know the PR closed or merged.
	var state string
	var merged bool
	err := s.db.QueryRowContext(ctx, `SELECT state, merged FROM task_run_prs WHERE run_id=? AND repo=? AND pr_number=?`,
		runID, pr.Repository, pr.Number).Scan(&state, &merged)
	if err == nil && (state != taskRunPRStateOpen || merged) {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Re-checked under the write lock: another run may have claimed it since.
	if claimed, err := workflowV2CIPassedClaimed(ctx, tx, tenantID, key); err != nil || claimed {
		return err
	}
	url := pr.URL
	if url == "" {
		url = fmt.Sprintf("https://github.com/%s/pull/%d", pr.Repository, pr.Number)
	}
	observed := now().UTC()
	claimed, err := recordTaskRunEventIfNewTx(tx, TaskRunEvent{
		TenantID: tenantID, RunID: runID, EventKey: key,
		Source: taskRunSourceGitHub, EventType: taskRunEventPRCIPassed, EventTime: observed, ObservedAt: observed,
		ActorType: taskRunActorSystem, InteractionRole: taskRunInteractionNeutral,
		TargetType: "pull_request", TargetURL: url,
		Detail: map[string]any{"repo": pr.Repository, "prNumber": pr.Number, "url": url, "headSha": pr.HeadSHA},
	})
	if err != nil || !claimed {
		return err
	}
	if err := materializeTaskRunTx(tx, runID); err != nil {
		return err
	}
	return tx.Commit()
}

const workflowV2CIPassedClaimedQuery = `SELECT 1 FROM task_run_events
	WHERE tenant_id=? AND event_type='pr_ci_passed' AND event_key=? LIMIT 1`

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// workflowV2CIPassedClaimed names event_type as a literal so SQLite can use
// the partial idx_task_run_events_pr_ci_passed index; a bound parameter would
// not prove the index's WHERE clause and the lookup would scan the tenant.
func workflowV2CIPassedClaimed(ctx context.Context, q rowQueryer, tenantID, key string) (bool, error) {
	var found int
	err := q.QueryRowContext(ctx, workflowV2CIPassedClaimedQuery, tenantID, key).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
