package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/hub/workflowv2"
	typesv2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
)

const ciPassedTestPRURL = "https://github.com/org/api/pull/10"

// ciPassedTestRun creates a workflow v2 run linked to its own task run and
// delivers PR org/api#10 at head through the hub's observed store.
func ciPassedTestRun(t *testing.T, s *Server, db *sql.DB, runID, head string, draft bool) (*workflowv2.Store, typesv2.VerifiedPullRequest) {
	t.Helper()
	taskRunID := "task-" + runID
	insertTaskRunAnalyticsAPIRun(t, db, apiRunFixture{RunID: taskRunID, AttemptID: "attempt-" + taskRunID,
		ClawID: "claw-" + runID, TenantID: "test-tenant-id", OwnerType: taskRunOwnerWorkflow, StartedAt: 1760000000000})
	store := s.workflowV2Store()
	run, err := store.CreateRun(context.Background(), workflowv2.CreateRunRequest{
		ID: runID, TenantID: "test-tenant-id", InitialClawID: "claw-" + runID, TaskRunID: taskRunID,
		WorkspaceYAML: []byte(workflowV2GitHubWorkspaceYAML), WorkflowYAML: []byte(workflowV2GitHubWorkflowYAML),
	})
	if err != nil {
		t.Fatal(err)
	}
	verified, err := store.SubmitDelivery(context.Background(), run.ID, run.CurrentAttemptID, typesv2.DeliveryManifest{
		PullRequests: []typesv2.PullRequestClaim{{URL: ciPassedTestPRURL}},
	}, workflowv2.PullRequestVerifierFunc(func(context.Context, workflowv2.Run, *typesv2.Workspace,
		typesv2.PullRequestClaim) (typesv2.VerifiedPullRequest, error) {
		return ciPassedTestPR(head, "open", draft), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	return store, verified[0]
}

func ciPassedTestPR(head, state string, draft bool) typesv2.VerifiedPullRequest {
	observed := time.Date(2026, 8, 9, 11, 59, 0, 0, time.UTC)
	return typesv2.VerifiedPullRequest{URL: ciPassedTestPRURL, RepositoryName: "api", Repository: "org/api", Number: 10,
		SourceBranch: "feature", BaseBranch: "main", HeadSHA: head, State: state, Draft: draft, VerifiedAt: observed,
		Provenance: typesv2.EvidenceProvenance{Producer: string(workflowv2.ProducerSourceControl),
			Connection: "github", ObservedAt: observed}}
}

// recordCICheck records one CI check result for the PR's current head
// through the webhook evidence path.
func recordCICheck(t *testing.T, store *workflowv2.Store, runID string, pr typesv2.VerifiedPullRequest, check, status string) {
	t.Helper()
	observed := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	if _, err := store.RecordEvidence(context.Background(), workflowv2.EvidenceInput{
		RunID: runID, PRID: pr.ID, HeadSHA: pr.HeadSHA, Domain: "ci", Connection: "github-actions",
		ExternalID: check + "-" + pr.HeadSHA, Kind: check, Status: status,
		Payload: map[string]interface{}{"pipeline": "github-pr"}, ObservedAt: observed,
		Provenance: typesv2.EvidenceProvenance{Producer: string(workflowv2.ProducerCI), Connection: "github-actions", ObservedAt: observed},
	}, workflowv2.ProducerCI); err != nil {
		t.Fatal(err)
	}
}

func ciPassedEvents(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT event_key, run_id FROM task_run_events WHERE event_type=?`, taskRunEventPRCIPassed)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	events := map[string]string{}
	for rows.Next() {
		var key, runID string
		if err := rows.Scan(&key, &runID); err != nil {
			t.Fatal(err)
		}
		events[key] = runID
	}
	return events
}

func reconcileCIPassedTestPR(t *testing.T, store *workflowv2.Store, kind string, pr typesv2.VerifiedPullRequest) typesv2.VerifiedPullRequest {
	t.Helper()
	targets, err := store.ActiveDeliveryTargets(context.Background(), "org/api", 10)
	if err != nil || len(targets) != 1 {
		t.Fatalf("delivery targets = %#v, %v", targets, err)
	}
	pr.ID = targets[0].PRID
	pr.Provenance.ObservedAt = time.Date(2026, 8, 9, 12, 30, 0, 0, time.UTC)
	if _, err := store.ReconcilePullRequest(context.Background(), targets[0], "", kind, pr); err != nil {
		t.Fatal(err)
	}
	return pr
}

func TestWorkflowV2CIPassedRecordedOncePerHead(t *testing.T) {
	s, db := NewTestServerWithConfig(t, nil, "", "", "")
	store, pr := ciPassedTestRun(t, s, db, "run-ci-passed", "head-1", false)

	recordCICheck(t, store, "run-ci-passed", pr, "lint", "success")
	if events := ciPassedEvents(t, db); len(events) != 0 {
		t.Fatalf("pending CI recorded %v", events)
	}
	recordCICheck(t, store, "run-ci-passed", pr, "unit", "success")
	recordCICheck(t, store, "run-ci-passed", pr, "unit", "success")
	events := ciPassedEvents(t, db)
	if len(events) != 1 || events["pr_ci_passed:org:api#10:head-1"] != "task-run-ci-passed" {
		t.Fatalf("events after satisfied CI = %v, want one for head-1", events)
	}
	var detail string
	if err := db.QueryRow(`SELECT detail FROM task_run_events WHERE event_type=?`, taskRunEventPRCIPassed).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(detail), &got); err != nil {
		t.Fatal(err)
	}
	if got["repo"] != "org/api" || got["prNumber"] != float64(10) || got["url"] != ciPassedTestPRURL || got["headSha"] != "head-1" {
		t.Fatalf("detail = %s, want repo, prNumber, url and headSha", detail)
	}

	// A new head supersedes the old evidence; passing again is a new event.
	pr = reconcileCIPassedTestPR(t, store, "pull_request.head_changed", ciPassedTestPR("head-2", "open", false))
	recordCICheck(t, store, "run-ci-passed", pr, "lint", "success")
	recordCICheck(t, store, "run-ci-passed", pr, "unit", "success")
	events = ciPassedEvents(t, db)
	if len(events) != 2 || events["pr_ci_passed:org:api#10:head-2"] == "" {
		t.Fatalf("events after new head = %v, want head-1 and head-2", events)
	}
}

func TestWorkflowV2CIPassedSkipsUnsatisfiedCI(t *testing.T) {
	s, db := NewTestServerWithConfig(t, nil, "", "", "")
	store, pr := ciPassedTestRun(t, s, db, "run-ci-failed", "head-1", false)
	recordCICheck(t, store, "run-ci-failed", pr, "lint", "success")
	recordCICheck(t, store, "run-ci-failed", pr, "unit", "failure")
	if events := ciPassedEvents(t, db); len(events) != 0 {
		t.Fatalf("unsatisfied CI recorded %v", events)
	}
}

// A draft PR is not ready for review; the event waits for ready_for_review,
// which reconciles the PR as verified_open.
func TestWorkflowV2CIPassedWaitsForDraftToBeReady(t *testing.T) {
	s, db := NewTestServerWithConfig(t, nil, "", "", "")
	store, pr := ciPassedTestRun(t, s, db, "run-ci-draft", "head-1", true)
	recordCICheck(t, store, "run-ci-draft", pr, "lint", "success")
	recordCICheck(t, store, "run-ci-draft", pr, "unit", "success")
	if events := ciPassedEvents(t, db); len(events) != 0 {
		t.Fatalf("draft PR recorded %v", events)
	}
	reconcileCIPassedTestPR(t, store, "pull_request.verified_open", ciPassedTestPR("head-1", "open", false))
	if events := ciPassedEvents(t, db); len(events) != 1 {
		t.Fatalf("events after ready_for_review = %v, want one", events)
	}
}

func TestWorkflowV2CIPassedSkipsClosedPullRequests(t *testing.T) {
	s, db := NewTestServerWithConfig(t, nil, "", "", "")
	store, pr := ciPassedTestRun(t, s, db, "run-ci-closed", "head-1", false)
	// The task run already knows the PR closed: the delivery row lags behind.
	if err := s.associateTaskRunPR(TaskRunPR{RunID: "task-run-ci-closed", Repo: "org/api", PRNumber: 10,
		URL: ciPassedTestPRURL, State: taskRunPRStateClosed, Merged: true}); err != nil {
		t.Fatal(err)
	}
	recordCICheck(t, store, "run-ci-closed", pr, "lint", "success")
	recordCICheck(t, store, "run-ci-closed", pr, "unit", "success")
	if events := ciPassedEvents(t, db); len(events) != 0 {
		t.Fatalf("PR closed in the task run recorded %v", events)
	}

	for _, state := range []string{"closed", "merged"} {
		s.recordWorkflowV2CIPassedEvents(context.Background(), "run-ci-closed", workflowv2.DeliveryPolicyResult{
			PullRequests: []workflowv2.DeliveryPolicyPullRequest{{Repository: "org/api", Number: 11,
				State: state, HeadSHA: "head-1", CIStatus: "satisfied"}},
		})
	}
	if events := ciPassedEvents(t, db); len(events) != 0 {
		t.Fatalf("closed or merged delivery recorded %v", events)
	}
}

// A cron run that adopts an open PR whose head did not move must not
// announce it again, even though it is a different task run.
func TestWorkflowV2CIPassedDedupesAcrossRuns(t *testing.T) {
	s, db := NewTestServerWithConfig(t, nil, "", "", "")
	store, pr := ciPassedTestRun(t, s, db, "run-ci-first", "head-1", false)
	recordCICheck(t, store, "run-ci-first", pr, "lint", "success")
	recordCICheck(t, store, "run-ci-first", pr, "unit", "success")
	if err := store.CancelActivation(context.Background(), "run-ci-first", "finished"); err != nil {
		t.Fatal(err)
	}

	store, pr = ciPassedTestRun(t, s, db, "run-ci-second", "head-1", false)
	recordCICheck(t, store, "run-ci-second", pr, "lint", "success")
	recordCICheck(t, store, "run-ci-second", pr, "unit", "success")
	events := ciPassedEvents(t, db)
	if len(events) != 1 || events["pr_ci_passed:org:api#10:head-1"] != "task-run-ci-first" {
		t.Fatalf("events = %v, want only the first run's", events)
	}
}

func TestWorkflowV2CIPassedSkipsRunWithoutTaskRun(t *testing.T) {
	s, db := NewTestServerWithConfig(t, nil, "", "", "")
	store := s.workflowV2Store()
	run, err := store.CreateRun(context.Background(), workflowv2.CreateRunRequest{
		ID: "run-ci-orphan", TenantID: "test-tenant-id", InitialClawID: "claw-orphan",
		WorkspaceYAML: []byte(workflowV2GitHubWorkspaceYAML), WorkflowYAML: []byte(workflowV2GitHubWorkflowYAML),
	})
	if err != nil {
		t.Fatal(err)
	}
	verified, err := store.SubmitDelivery(context.Background(), run.ID, run.CurrentAttemptID, typesv2.DeliveryManifest{
		PullRequests: []typesv2.PullRequestClaim{{URL: ciPassedTestPRURL}},
	}, workflowv2.PullRequestVerifierFunc(func(context.Context, workflowv2.Run, *typesv2.Workspace,
		typesv2.PullRequestClaim) (typesv2.VerifiedPullRequest, error) {
		return ciPassedTestPR("head-1", "open", false), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	recordCICheck(t, store, run.ID, verified[0], "lint", "success")
	recordCICheck(t, store, run.ID, verified[0], "unit", "success")
	if events := ciPassedEvents(t, db); len(events) != 0 {
		t.Fatalf("run without a task run recorded %v", events)
	}
}

// assertCIPassedClaimUsesIndex fails unless the claim lookup searches the
// partial pr_ci_passed index instead of walking a tenant's events.
func assertCIPassedClaimUsesIndex(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.Query(`EXPLAIN QUERY PLAN `+workflowV2CIPassedClaimedQuery, "tenant", "key")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(plan) != 1 || !strings.Contains(plan[0], "USING COVERING INDEX idx_task_run_events_pr_ci_passed (tenant_id=? AND event_key=?)") {
		t.Fatalf("claim lookup plan = %q, want a search on idx_task_run_events_pr_ci_passed", plan)
	}
}

func TestWorkflowV2CIPassedClaimUsesIndex(t *testing.T) {
	_, db := NewTestServerWithConfig(t, nil, "", "", "")
	assertCIPassedClaimUsesIndex(t, db)
}

const ciPassedAdoptionWorkspace = `
schema_version: 2
name: adoption
repositories:
  repo:
    provider: github
    repository: owner/repo
    source_control: github
source_control:
  connections:
    github:
      provider: github
ci:
  connections:
    github-actions:
      provider: github_actions
      source_control: github
  pipelines:
    github-pr:
      connection: github-actions
      repository: repo
      workflow: ci.yml
`

const ciPassedAdoptionWorkflow = `
schema_version: 2
name: adoption
enabled: true
initial_state: working
states:
  working:
    phase: build
  reviewing:
    phase: review
transitions:
  adopted:
    from: working
    on: delivery.adopted
    to: reviewing
ci:
  policies:
    merge-ready:
      all:
        - pipeline: github-pr
          checks: [lint, unit]
      satisfied_for: current_pr_head
delivery:
  pull_requests:
    ci_policy: merge-ready
    branches:
      - repository: repo
        pattern: deps/ts-minor-*
`

// Adoption reads GitHub's draft flag: an adopted draft PR whose CI passes is
// not announced as ready for review.
func TestWorkflowV2CIPassedAdoptedDraftWaits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		draft bool
		want  int
	}{
		{name: "draft", draft: true, want: 0},
		{name: "ready", draft: false, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, db := newTaskRunAnalyticsTestServer(t, "adoption-claw")
			parent, _ := startTaskRunForTest(t, s, "adoption-claw", "adoption")
			branchSweepTestToken(s)
			oldClient := defaultGitHubClient
			defaultGitHubClient = newGitHubClient()
			t.Cleanup(func() { defaultGitHubClient = oldClient })
			defaultGitHubClient.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/repos/owner/repo/pulls" {
					return githubAppTokenResponse(404, `{}`), nil
				}
				body, _ := json.Marshal([]any{map[string]any{"number": 1, "html_url": "https://github.com/owner/repo/pull/1",
					"state": "open", "draft": tc.draft, "user": map[string]string{"login": "factory-app[bot]", "type": "Bot"},
					"head": map[string]any{"ref": "deps/ts-minor-1", "sha": "head", "repo": map[string]string{"full_name": "owner/repo"}},
					"base": map[string]string{"ref": "main"}}})
				return githubAppTokenResponse(200, string(body)), nil
			})}

			store := s.workflowV2Store()
			run, err := store.CreateRun(ctx, workflowv2.CreateRunRequest{ID: "adoption-run", TenantID: "test-tenant-id",
				InitialClawID: "adoption-claw", TaskRunID: parent, WorkspaceYAML: []byte(ciPassedAdoptionWorkspace),
				WorkflowYAML: []byte(ciPassedAdoptionWorkflow), ActivationPending: true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.AssembleOrganizationContext(ctx, run.ID, workspaceFileKnowledgeResolver(nil)); err != nil {
				t.Fatal(err)
			}
			if err := s.completeWorkflowV2Activation(ctx, store, run.ID); err != nil {
				t.Fatal(err)
			}
			var pr typesv2.VerifiedPullRequest
			var draft bool
			if err := db.QueryRow(`SELECT id, current_head_sha, draft FROM workflow_v2_delivery_prs WHERE run_id=?`,
				run.ID).Scan(&pr.ID, &pr.HeadSHA, &draft); err != nil {
				t.Fatal(err)
			}
			if draft != tc.draft {
				t.Fatalf("adopted draft = %v, want %v", draft, tc.draft)
			}
			recordCICheck(t, store, run.ID, pr, "lint", "success")
			recordCICheck(t, store, run.ID, pr, "unit", "success")
			if events := ciPassedEvents(t, db); len(events) != tc.want {
				t.Fatalf("events = %v, want %d", events, tc.want)
			}
		})
	}
}

// The periodic reconciler repairs a draft flag a missed webhook left stale,
// in both directions, so pr_ci_passed follows the PR's real draft state.
func TestWorkflowV2CIPassedReconcilesMissedDraftChange(t *testing.T) {
	s, db := NewTestServerWithConfig(t, nil, "", "", "")
	store, pr := ciPassedTestRun(t, s, db, "run-ci-draft-drift", "head-1", true)
	recordCICheck(t, store, "run-ci-draft-drift", pr, "lint", "success")
	recordCICheck(t, store, "run-ci-draft-drift", pr, "unit", "success")
	if events := ciPassedEvents(t, db); len(events) != 0 {
		t.Fatalf("draft PR recorded %v", events)
	}

	targets, err := store.ActiveDeliveryTargets(context.Background(), "org/api", 10)
	if err != nil || len(targets) != 1 || !targets[0].Draft {
		t.Fatalf("delivery targets = %#v, %v, want one draft target", targets, err)
	}
	kind := workflowV2ReconciledPREventKind(targets[0], ciPassedTestPR("head-1", "open", false))
	if kind != "pull_request.updated" {
		t.Fatalf("event kind for a missed ready_for_review = %q, want pull_request.updated", kind)
	}
	reconcileCIPassedTestPR(t, store, kind, ciPassedTestPR("head-1", "open", false))
	if events := ciPassedEvents(t, db); len(events) != 1 {
		t.Fatalf("events after reconciling ready = %v, want one", events)
	}

	targets, err = store.ActiveDeliveryTargets(context.Background(), "org/api", 10)
	if err != nil || len(targets) != 1 || targets[0].Draft {
		t.Fatalf("delivery targets = %#v, %v, want one ready target", targets, err)
	}
	if kind := workflowV2ReconciledPREventKind(targets[0], ciPassedTestPR("head-1", "open", true)); kind != "pull_request.updated" {
		t.Fatalf("event kind for a missed converted_to_draft = %q, want pull_request.updated", kind)
	}
	if kind := workflowV2ReconciledPREventKind(targets[0], ciPassedTestPR("head-1", "open", false)); kind != "" {
		t.Fatalf("event kind for an unchanged PR = %q, want none", kind)
	}
}
