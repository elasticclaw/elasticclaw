package workflowv2_test

import (
	"context"
	"strings"
	"testing"
	"time"

	workflowv2 "github.com/elasticclaw/elasticclaw/pkg/hub/workflowv2"
	typesv2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
)

func TestDeliveryPolicyReportsPerPullRequestCIStatus(t *testing.T) {
	db := openRuntimeDB(t)
	store := workflowv2.NewStore(db)
	var observed []workflowv2.DeliveryPolicyResult
	store.SetDeliveryPolicyObserver(func(_ context.Context, runID string, result workflowv2.DeliveryPolicyResult) {
		if runID != "run-per-pr" {
			t.Errorf("observer run = %q", runID)
		}
		observed = append(observed, result)
	})
	_, pr := createPolicyDelivery(t, store, "run-per-pr", "head-1", "open")

	result := recordPolicyEvidence(t, store, "run-per-pr", pr, "ci", "github-actions", "lint-run", "lint", "success",
		map[string]interface{}{"pipeline": "github-pr"}, workflowv2.ProducerCI)
	if len(result.PullRequests) != 1 || result.PullRequests[0].CIStatus != "pending" {
		t.Fatalf("per-PR result after lint = %#v", result.PullRequests)
	}
	result = recordPolicyEvidence(t, store, "run-per-pr", pr, "ci", "github-actions", "unit-run", "unit", "success",
		map[string]interface{}{"pipeline": "github-pr"}, workflowv2.ProducerCI)
	want := workflowv2.DeliveryPolicyPullRequest{ID: pr.ID, Repository: "org/api", Number: 10, URL: pr.URL,
		State: "open", HeadSHA: "head-1", CIStatus: "satisfied"}
	if len(result.PullRequests) != 1 || result.PullRequests[0] != want {
		t.Fatalf("per-PR result = %#v, want %#v", result.PullRequests, want)
	}
	if !result.CISatisfied || result.CIStatus != "satisfied" {
		t.Fatalf("aggregate CI result changed: %#v", result)
	}
	if len(observed) == 0 || observed[len(observed)-1].Revision != result.Revision {
		t.Fatalf("observer saw %d evaluations, last %#v; want the returned result", len(observed), observed)
	}
}

func TestDeliveryPolicyPerPullRequestCIStatusEmptyWithoutCIPolicy(t *testing.T) {
	db := openRuntimeDB(t)
	store := workflowv2.NewStore(db)
	workflowYAML := strings.Replace(policyWorkflowYAML, "    ci_policy: merge-ready\n", "", 1)
	if _, err := store.CreateRun(context.Background(), workflowv2.CreateRunRequest{
		ID: "run-no-ci", TenantID: "tenant-1", WorkspaceYAML: []byte(policyWorkspaceYAML), WorkflowYAML: []byte(workflowYAML),
	}); err != nil {
		t.Fatal(err)
	}
	attempt, err := store.StartAttempt(context.Background(), "run-no-ci", "claw-no-ci")
	if err != nil {
		t.Fatal(err)
	}
	prURL := "https://github.example/org/api/pull/10"
	if _, err := store.SubmitDelivery(context.Background(), "run-no-ci", attempt.ID, typesv2.DeliveryManifest{
		PullRequests: []typesv2.PullRequestClaim{{URL: prURL}},
	}, workflowv2.PullRequestVerifierFunc(func(context.Context, workflowv2.Run, *typesv2.Workspace,
		typesv2.PullRequestClaim) (typesv2.VerifiedPullRequest, error) {
		now := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
		return typesv2.VerifiedPullRequest{URL: prURL, RepositoryName: "api", Repository: "org/api", Number: 10,
			SourceBranch: "feature", BaseBranch: "main", HeadSHA: "head-1", State: "open", VerifiedAt: now,
			Provenance: typesv2.EvidenceProvenance{Producer: string(workflowv2.ProducerSourceControl), ObservedAt: now}}, nil
	})); err != nil {
		t.Fatal(err)
	}
	result, err := store.EvaluateDeliveryPolicy(context.Background(), "run-no-ci")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.PullRequests) != 1 || result.PullRequests[0].CIStatus != "" {
		t.Fatalf("per-PR result without CI policy = %#v", result.PullRequests)
	}
}

func TestDeliveryPolicyReportsDraftFromVerifiedPullRequest(t *testing.T) {
	db := openRuntimeDB(t)
	store := workflowv2.NewStore(db)
	_, pr := createPolicyDelivery(t, store, "run-draft", "head-1", "open")
	before, err := store.EvaluateDeliveryPolicy(context.Background(), "run-draft")
	if err != nil {
		t.Fatal(err)
	}
	if before.PullRequests[0].Draft {
		t.Fatalf("non-draft delivery reported draft: %#v", before.PullRequests)
	}
	targets, err := store.ActiveDeliveryTargets(context.Background(), "org/api", 10)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets = %#v, %v", targets, err)
	}
	pr.Draft = true
	pr.Provenance.ObservedAt = time.Date(2026, 8, 8, 12, 5, 0, 0, time.UTC)
	if _, err := store.ReconcilePullRequest(context.Background(), targets[0], "", "pull_request.updated", pr); err != nil {
		t.Fatal(err)
	}
	after, err := store.EvaluateDeliveryPolicy(context.Background(), "run-draft")
	if err != nil {
		t.Fatal(err)
	}
	if !after.PullRequests[0].Draft {
		t.Fatalf("converted_to_draft not reported: %#v", after.PullRequests)
	}
	// Draft is reported, not evaluated: it must not move the policy revision.
	if after.Revision != before.Revision {
		t.Fatalf("draft changed the policy revision: %s -> %s", before.Revision, after.Revision)
	}
}
