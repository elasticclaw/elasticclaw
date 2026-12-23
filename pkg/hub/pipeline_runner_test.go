package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/hub/pipeline"
	"github.com/elasticclaw/elasticclaw/pkg/types"
	"gopkg.in/yaml.v3"
)

const terminalTestPipelineYAML = `
stages:
  - id: working
    entry: true
  - id: update-deps
    triggers:
      - message_contains: "[UPDATE_DEPS]"
    on_enter:
      run:
        command: echo updated
        output: update_result
  - id: ready_to_merge
    terminal: true
`

// newTerminalStageTestServer returns a connected factory claw in stage, using
// terminalTestPipelineYAML.
func newTerminalStageTestServer(t *testing.T, stage string) (*Server, *sql.DB, string) {
	t.Helper()
	s, db, _ := newClawRetryTestServer(t, "connected")
	s.hubCfg.Factories = []*types.FactoryConfig{{Name: "terminal-test", PipelineYAML: terminalTestPipelineYAML}}
	const clawID = "retry-claw"
	if _, err := db.Exec(`UPDATE claws SET tags='["factory:terminal-test"]', pipeline_stage=?, provider_id='test-instance' WHERE id=?`, stage, clawID); err != nil {
		t.Fatal(err)
	}
	return s, db, clawID
}

func assertNoUpdateDepsRun(t *testing.T, s *Server, clawID string) {
	t.Helper()
	if got := s.getPipelineStage(clawID); got != "ready_to_merge" {
		t.Fatalf("stage = %q, want ready_to_merge", got)
	}
	if _, ran := s.loadPipelineOutputs(clawID)["update_result"]; ran {
		t.Fatal("update-deps on_enter ran after the terminal stage")
	}
}

// TestPipelineTerminalStageWrittenAfterGuard covers a concurrent transition
// writing the terminal stage after the early check read a non-terminal one:
// the claim itself must refuse to leave the terminal stage.
func TestPipelineTerminalStageWrittenAfterGuard(t *testing.T) {
	s, db, clawID := newTerminalStageTestServer(t, "working")
	afterTerminalStageGuard = func(id string) {
		if _, err := db.Exec(`UPDATE claws SET pipeline_stage='ready_to_merge' WHERE id=?`, id); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { afterTerminalStageGuard = nil })

	if s.checkPipelineMessageTriggers(clawID, "[UPDATE_DEPS]") {
		t.Fatal("transition claimed over a concurrently written terminal stage")
	}
	assertNoUpdateDepsRun(t, s, clawID)
}

func TestClaimPipelineStageTransitionBlockedFrom(t *testing.T) {
	s, _, clawID := newTerminalStageTestServer(t, "ready_to_merge")
	if s.claimPipelineStageTransition(clawID, "update-deps", "ready_to_merge") {
		t.Fatal("claim left a blocked stage")
	}
	if !s.claimPipelineStageTransition(clawID, "update-deps") {
		t.Fatal("unguarded claim should still win")
	}
	if !s.claimPipelineStageTransition(clawID, "working", "ready_to_merge") {
		t.Fatal("guarded claim from a non-blocked stage should win")
	}
}

func TestPRConditionsIgnoredAfterTerminalStage(t *testing.T) {
	s, db, clawID := newTerminalStageTestServer(t, "ready_to_merge")
	pr := clawPR{id: "pr-terminal", clawID: clawID, prURL: "https://github.com/o/r/pull/1"}
	if _, err := db.Exec(`INSERT INTO claw_prs(id, claw_id, repo, pr_number, pr_url, created_at) VALUES(?,?,?,?,?,datetime('now'))`, pr.id, pr.clawID, "o/r", 1, pr.prURL); err != nil {
		t.Fatal(err)
	}
	ctx, ok := s.findPipelineContextForClaw(clawID)
	if !ok {
		t.Fatal("pipeline context not found")
	}
	stage := parsePipelineForContext(ctx).StageByID("update-deps")
	s.firePRConditions(pr, *stage, ctx)

	assertNoUpdateDepsRun(t, s, clawID)
	var fired int
	if err := db.QueryRow(`SELECT pr_conditions_fired FROM claw_prs WHERE id=?`, pr.id).Scan(&fired); err != nil {
		t.Fatal(err)
	}
	if fired != 0 {
		t.Fatalf("pr_conditions_fired = %d, want 0", fired)
	}
}

func TestPipelineTriggersAfterTerminalStage(t *testing.T) {
	for _, tt := range []struct {
		name    string
		stage   string
		retry   bool
		wantRun bool
	}{
		{name: "terminal", stage: "ready_to_merge"},
		{name: "non-terminal", stage: "working", wantRun: true},
		{name: "retry", stage: "working", retry: true, wantRun: true},
		{name: "new run", wantRun: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, db, _ := newClawRetryTestServer(t, "offline")
			s.hubCfg.Factories = []*types.FactoryConfig{{Name: "terminal-test", PipelineYAML: terminalTestPipelineYAML}}
			const clawID = "retry-claw"
			if _, err := db.Exec(`UPDATE claws SET tags='["factory:terminal-test"]', pipeline_stage=? WHERE id=?`, tt.stage, clawID); err != nil {
				t.Fatal(err)
			}
			if tt.retry {
				reset, err := s.resetClawForRetry("tenant", clawID, "", "retrying", "")
				if err != nil || !reset {
					t.Fatalf("reset for retry = %v, %v", reset, err)
				}
				if got := s.getPipelineStage(clawID); got != tt.stage {
					t.Fatalf("retry stage = %q, want %q", got, tt.stage)
				}
			}
			if _, err := db.Exec(`UPDATE claws SET status='connected', provider_id='test-instance' WHERE id=?`, clawID); err != nil {
				t.Fatal(err)
			}
			if tt.stage == "" {
				s.initializePipelineEntryIfNeeded(clawID)
				if got := s.getPipelineStage(clawID); got != "working" {
					t.Fatalf("entry stage = %q, want working", got)
				}
			}
			if got := s.checkPipelineMessageTriggers(clawID, "[UPDATE_DEPS]"); got != tt.wantRun {
				t.Fatalf("transition = %v, want %v", got, tt.wantRun)
			}
			wantStage := tt.stage
			if tt.wantRun {
				wantStage = "update-deps"
			}
			if got := s.getPipelineStage(clawID); got != wantStage {
				t.Fatalf("stage = %q, want %q", got, wantStage)
			}
			_, ran := s.loadPipelineOutputs(clawID)["update_result"]
			if ran != tt.wantRun {
				t.Fatalf("on_enter command output present = %v, want %v", ran, tt.wantRun)
			}
			var commandNotices int
			if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=? AND content LIKE '%Running workflow command for stage%'`, clawID).Scan(&commandNotices); err != nil {
				t.Fatal(err)
			}
			if (commandNotices > 0) != tt.wantRun {
				t.Fatalf("on_enter command notices = %d, want run=%v", commandNotices, tt.wantRun)
			}
		})
	}
}

func TestTransitionPipelineStageSkipsDuplicateCurrentStage(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-duplicate-stage"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "MAR-56", "elasticclaw", "connected", "pr_opened",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID:    "pr_opened",
		Label: "PR Opened",
		OnEnter: pipeline.OnEnter{
			Inject: "PR created. Watch for CI results and review comments.",
		},
	}
	if s.transitionPipelineStageWithContext(clawID, stage, pipelineContext{}) {
		t.Fatalf("duplicate stage transition returned true")
	}

	var messageCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=?`, clawID).Scan(&messageCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if messageCount != 0 {
		t.Fatalf("duplicate stage transition injected %d messages, want 0", messageCount)
	}
	if got := s.getPipelineStage(clawID); got != "pr_opened" {
		t.Fatalf("pipeline stage = %q, want pr_opened", got)
	}
}

func TestTransitionPipelineStageSkipIfIssueLabelMatchesBeforeOnEnter(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-skip-if-label"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "workflow claw", "elasticclaw", "connected", "working",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	pipelineYAML := `
stages:
  - id: review_loop
    skip_if:
      issue_labels:
        labels: [no review loop]
      go_to: detect_android_changes
    on_enter:
      inject: "review loop should not run"
  - id: detect_android_changes
    on_enter:
      inject: "detect android changes"
`
	pl, err := pipeline.Parse([]byte(pipelineYAML))
	if err != nil {
		t.Fatalf("parse pipeline: %v", err)
	}
	ctx := pipelineContext{
		Workflow:             &types.WorkflowConfig{PipelineYAML: pipelineYAML},
		IssueLabelsAvailable: true,
		IssueLabels:          []string{"No Review Loop"},
	}
	if !s.transitionPipelineStageWithContext(clawID, pl.Stages[0], ctx) {
		t.Fatalf("stage transition returned false")
	}
	if got := s.getPipelineStage(clawID); got != "detect_android_changes" {
		t.Fatalf("pipeline stage = %q, want detect_android_changes", got)
	}

	var messages []string
	rows, err := db.Query(`SELECT content FROM messages WHERE claw_id=? ORDER BY created_at, id`, clawID)
	if err != nil {
		t.Fatalf("select messages: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			t.Fatalf("scan message: %v", err)
		}
		messages = append(messages, content)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("message rows: %v", err)
	}
	joined := strings.Join(messages, "\n")
	if strings.Contains(joined, "review loop should not run") {
		t.Fatalf("skipped stage on_enter ran unexpectedly:\n%s", joined)
	}
	if !strings.Contains(joined, "detect android changes") {
		t.Fatalf("target stage on_enter did not run:\n%s", joined)
	}
}

func TestTransitionPipelineStageIssueLabelSkipAvailabilityDefaults(t *testing.T) {
	tests := []struct {
		name                   string
		pipelineYAML           string
		issueLabels            []string
		issueLabelsAvailable   bool
		templateFileLabelsJSON string
		wantStage              string
		wantMessage            string
		rejectMessage          string
	}{
		{
			name: "skip_if does not skip without labels",
			pipelineYAML: `
stages:
  - id: review_loop
    skip_if:
      issue_labels:
        labels: [no review loop]
      go_to: detect_android_changes
    on_enter:
      inject: "review loop ran"
  - id: detect_android_changes
    on_enter:
      inject: "detect android changes"
`,
			wantStage:     "review_loop",
			wantMessage:   "review loop ran",
			rejectMessage: "detect android changes",
		},
		{
			name: "skip_if skips with labels loaded from claw snapshot",
			pipelineYAML: `
stages:
  - id: review_loop
    skip_if:
      issue_labels:
        labels: [no review loop]
      go_to: detect_android_changes
    on_enter:
      inject: "review loop ran"
  - id: detect_android_changes
    on_enter:
      inject: "detect android changes"
`,
			templateFileLabelsJSON: `["no review loop"]`,
			wantStage:              "detect_android_changes",
			wantMessage:            "detect android changes",
			rejectMessage:          "review loop ran",
		},
		{
			name: "skip_unless skips without labels",
			pipelineYAML: `
stages:
  - id: review_loop
    skip_unless:
      issue_labels:
        labels: [with review loop]
      go_to: detect_android_changes
    on_enter:
      inject: "review loop ran"
  - id: detect_android_changes
    on_enter:
      inject: "detect android changes"
`,
			wantStage:     "detect_android_changes",
			wantMessage:   "detect android changes",
			rejectMessage: "review loop ran",
		},
		{
			name: "skip_unless skips when available labels do not match",
			pipelineYAML: `
stages:
  - id: review_loop
    skip_unless:
      issue_labels:
        labels: [with review loop]
      go_to: detect_android_changes
    on_enter:
      inject: "review loop ran"
  - id: detect_android_changes
    on_enter:
      inject: "detect android changes"
`,
			issueLabelsAvailable: true,
			issueLabels:          []string{"other label"},
			wantStage:            "detect_android_changes",
			wantMessage:          "detect android changes",
			rejectMessage:        "review loop ran",
		},
		{
			name: "skip_unless does not skip when available labels match",
			pipelineYAML: `
stages:
  - id: review_loop
    skip_unless:
      issue_labels:
        labels: [with review loop]
      go_to: detect_android_changes
    on_enter:
      inject: "review loop ran"
  - id: detect_android_changes
    on_enter:
      inject: "detect android changes"
`,
			issueLabelsAvailable: true,
			issueLabels:          []string{"With Review Loop"},
			wantStage:            "review_loop",
			wantMessage:          "review loop ran",
			rejectMessage:        "detect android changes",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

			clawID := "claw-" + strings.ReplaceAll(tt.name, " ", "-")
			templateFiles := "{}"
			if tt.templateFileLabelsJSON != "" {
				templateFiles = `{"` + issueLabelsTemplateFile + `":` + strconv.Quote(tt.templateFileLabelsJSON) + `}`
			}
			_, err := db.Exec(
				`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, template_files, created_at) VALUES(?,?,?,?,?,?,?,datetime('now'))`,
				clawID, "test-tenant-id", "workflow claw", "elasticclaw", "connected", "working", templateFiles,
			)
			if err != nil {
				t.Fatalf("insert claw: %v", err)
			}
			pl, err := pipeline.Parse([]byte(tt.pipelineYAML))
			if err != nil {
				t.Fatalf("parse pipeline: %v", err)
			}
			ctx := pipelineContext{
				Workflow:             &types.WorkflowConfig{PipelineYAML: tt.pipelineYAML},
				IssueLabelsAvailable: tt.issueLabelsAvailable,
				IssueLabels:          tt.issueLabels,
			}
			if !s.transitionPipelineStageWithContext(clawID, pl.Stages[0], ctx) {
				t.Fatalf("stage transition returned false")
			}
			if got := s.getPipelineStage(clawID); got != tt.wantStage {
				t.Fatalf("pipeline stage = %q, want %s", got, tt.wantStage)
			}
			var content string
			if err := db.QueryRow(`SELECT COALESCE(group_concat(content, '\n'),'') FROM messages WHERE claw_id=?`, clawID).Scan(&content); err != nil {
				t.Fatalf("select messages: %v", err)
			}
			if !strings.Contains(content, tt.wantMessage) {
				t.Fatalf("messages did not contain %q:\n%s", tt.wantMessage, content)
			}
			if strings.Contains(content, tt.rejectMessage) {
				t.Fatalf("messages unexpectedly contained %q:\n%s", tt.rejectMessage, content)
			}
		})
	}
}

func TestWorkflowIssueLabelsDoNotReplaceWorkspaceFile(t *testing.T) {
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	t.Setenv("ELASTICCLAW_NOOP_PROVIDER", "1")
	s, db := NewTestServerWithConfig(t, &types.HubConfig{
		Token:     "test-token",
		ClawToken: "test-claw-token",
		Providers: map[string]types.ProviderConfig{
			"noop": {Type: "noop"},
		},
	}, "", "", "")

	workspace := &types.WorkspaceConfig{
		SchemaVersion: "v1",
		Name:          "workspace-with-label-file",
		Files: map[string]string{
			"elasticclaw-config.yaml": "schema_version: v1\nname: workspace-with-label-file\nprovider: noop\n",
			"ISSUE_LABELS.json":       `{"user":"workspace file"}`,
		},
	}
	workflow := &types.WorkflowConfig{Name: "workflow", Provider: "noop"}

	clawID, _, err := s.createClawFromWorkflowWithOptions(workspace, workflow, workflowCreateOptions{
		issueLabelsAvailable: true,
		issueLabels:          []string{"with review loop"},
		reason:               "test",
	})
	if err != nil {
		t.Fatalf("createClawFromWorkflowWithOptions: %v", err)
	}

	var filesJSON string
	if err := db.QueryRow(`SELECT template_files FROM claws WHERE id=?`, clawID).Scan(&filesJSON); err != nil {
		t.Fatalf("select template files: %v", err)
	}
	var files map[string]string
	if err := json.Unmarshal([]byte(filesJSON), &files); err != nil {
		t.Fatalf("unmarshal template files: %v", err)
	}
	if got := files["ISSUE_LABELS.json"]; got != `{"user":"workspace file"}` {
		t.Fatalf("workspace ISSUE_LABELS.json = %q, want user file", got)
	}
	labels, ok := s.loadIssueLabelsForClaw(clawID)
	if !ok {
		t.Fatalf("expected issue labels metadata to be available")
	}
	if len(labels) != 1 || labels[0] != "with review loop" {
		t.Fatalf("issue labels = %#v, want [with review loop]", labels)
	}
}

func TestPipelineEntryInjectIncludesInitialPlanInstruction(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-initial-plan-pipeline"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, tags, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "workflow claw", "elasticclaw", "connected", `["workflow:github-issue"]`, "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID:    "entry",
		Label: "Entry",
		OnEnter: pipeline.OnEnter{
			Inject: "Read the GitHub issue and start work.",
		},
	}
	if !s.transitionPipelineStageWithContext(clawID, stage, pipelineContext{}) {
		t.Fatalf("stage transition returned false")
	}

	rows, err := db.Query(`SELECT content FROM messages WHERE claw_id=? AND role='hub' ORDER BY created_at`, clawID)
	if err != nil {
		t.Fatalf("select hub messages: %v", err)
	}
	defer rows.Close()
	var all []string
	foundPlan := false
	foundStageBanner := false
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			t.Fatal(err)
		}
		all = append(all, content)
		if strings.Contains(content, initialPlanWakeContent) && strings.Contains(content, "Task context:\nRead the GitHub issue and start work.") {
			foundPlan = true
		}
		if strings.Contains(content, "[hub] ▶ Stage:") {
			foundStageBanner = true
		}
	}
	if !foundPlan {
		t.Fatalf("pipeline inject did not include initial plan and task context:\n%s", strings.Join(all, "\n---\n"))
	}
	if !foundStageBanner {
		t.Fatalf("expected stage progress banner in transcript:\n%s", strings.Join(all, "\n---\n"))
	}
	if !s.hasSystemMarker(clawID, initialPlanRequiredMarker) {
		t.Fatalf("initial plan required marker was not inserted")
	}
}

func TestNormalizedWorkflowPlanGateSkipsFreeformPlan(t *testing.T) {
	// Regression: WorkflowStage used to drop plan_gate when re-marshaling into
	// PipelineYAML, so HasPlanGate was false and freeform plan still fired.
	raw := []byte(`
schema_version: v1
name: amazecrm-linear
stages:
  - id: plan
    entry: true
    on_enter:
      inject: write plan
  - id: plan_validate
    plan_gate: true
    triggers:
      - message_contains: "[PLAN_READY]"
    on_enter:
      run:
        command: echo ok
        output: plan
    gate:
      output: plan
      pass:
        path: status
        values: [ok]
`)
	var workflow types.WorkflowConfig
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := types.NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	pl, err := pipeline.Parse([]byte(workflow.PipelineYAML))
	if err != nil {
		t.Fatalf("parse pipeline: %v", err)
	}
	if !pl.HasPlanGate() {
		t.Fatalf("expected HasPlanGate after normalize; pipeline yaml:\n%s", workflow.PipelineYAML)
	}
}

func TestPipelineEntrySkipsFreeformPlanWhenPlanGatePresent(t *testing.T) {
	// Deterministic plan_gate owns approval — freeform wake must not be prepended
	// (would double-approve / freeze on keywords).
	factory := &types.FactoryConfig{
		Name: "plan-gate-factory",
		PipelineYAML: `
stages:
  - id: plan
    entry: true
    on_enter:
      inject: Write plan.json then say [PLAN_READY]
  - id: plan_validate
    plan_gate: true
    triggers:
      - message_contains: "[PLAN_READY]"
    on_enter:
      run:
        command: "echo '{\"status\":\"ok\"}'"
        output: plan
    gate:
      output: plan
      pass:
        path: status
        values: [ok]
      fail:
        path: status
        values: [incomplete]
      required: true
  - id: implement
    triggers:
      - gate_result:
          stage: plan_validate
          verdict: pass
    on_enter:
      inject: Proceed with implementation
`,
	}
	s, db := NewTestServerWithConfig(t, &types.HubConfig{
		Token:     "test-token",
		Factories: []*types.FactoryConfig{factory},
	}, "", "", "")

	const clawID = "claw-plan-gate-pipeline"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, tags, linear_issue_id, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "plan gate claw", "elasticclaw", "connected",
		`["factory:plan-gate-factory"]`, "AMA-109", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	if !s.clawEligibleForInitialPlan(clawID) {
		t.Fatal("expected issue-backed claw to be plan-eligible")
	}
	if !s.clawPipelineHasPlanGate(clawID) {
		t.Fatal("expected pipeline HasPlanGate via factory YAML")
	}
	if s.clawNeedsInitialPlan(clawID) {
		t.Fatal("freeform initial plan must be skipped when plan_gate is present")
	}

	stage := pipeline.Stage{
		ID:    "plan",
		Label: "Plan",
		OnEnter: pipeline.OnEnter{
			Inject: "Write plan.json then say [PLAN_READY]",
		},
	}
	if !s.transitionPipelineStageWithContext(clawID, stage, pipelineContext{Factory: factory, IssueID: "AMA-109"}) {
		t.Fatalf("stage transition returned false")
	}

	rows, err := db.Query(`SELECT content FROM messages WHERE claw_id=? AND role='hub'`, clawID)
	if err != nil {
		t.Fatalf("select hub messages: %v", err)
	}
	defer rows.Close()
	var all []string
	foundInject := false
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			t.Fatal(err)
		}
		all = append(all, content)
		if strings.Contains(content, initialPlanWakeContent) {
			t.Fatalf("must not prepend freeform plan wake when plan_gate present:\n%s", content)
		}
		if strings.Contains(content, "Write plan.json then say [PLAN_READY]") {
			foundInject = true
		}
	}
	if !foundInject {
		t.Fatalf("expected workflow inject among hub messages, got:\n%s", strings.Join(all, "\n---\n"))
	}
	if s.hasSystemMarker(clawID, initialPlanRequiredMarker) {
		t.Fatal("must not insert freeform plan-required marker when plan_gate present")
	}
}

func TestPlanGatePassMarksInitialPlanAccepted(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-plan-gate-accept"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}
	s.persistPipelineOutput(clawID, "plan_validate", "plan", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"status":"ok","understanding":"Add CI lint","area":".github/workflows","steps":["add workflow","verify"],"verification":"open PR and check CI"}`,
	})

	stage := pipeline.Stage{
		ID:       "plan_validate",
		Label:    "Plan validation",
		PlanGate: true,
		Gate: &pipeline.Gate{
			Output: "plan",
			Pass:   pipeline.GateCondition{Path: "status", Values: []string{"ok"}},
			Fail:   pipeline.GateCondition{Path: "status", Values: []string{"incomplete"}},
		},
	}
	if _, err := s.runOnEnter(clawID, stage, pipelineContext{}); err != nil {
		t.Fatalf("runOnEnter: %v", err)
	}
	if !s.hasSystemMarker(clawID, initialPlanAcceptedMarker) {
		t.Fatal("plan_gate pass should mark initial plan accepted (no freeform re-fire)")
	}
	if !s.hasSystemMarker(clawID, planGateAcceptedMarker(stage.ID)) {
		t.Fatal("plan_gate pass should mark per-stage accepted marker")
	}
	// No gate_result route in this test — proceed should be injected for the agent.
	var proceedCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=? AND content=?`, clawID, planGateProceedContent).Scan(&proceedCount); err != nil {
		t.Fatal(err)
	}
	if proceedCount != 1 {
		t.Fatalf("proceed inject count = %d, want 1 when unrouted", proceedCount)
	}
	// Plan summary should appear in the transcript for human observers.
	var summaryCount int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE claw_id=? AND content LIKE ?`,
		clawID, "%Approved plan summary:%Add CI lint%",
	).Scan(&summaryCount); err != nil {
		t.Fatal(err)
	}
	if summaryCount != 1 {
		t.Fatalf("expected plan summary notice, got %d", summaryCount)
	}
}

func TestFormatPlanGateSummary(t *testing.T) {
	got := formatPlanGateSummary(map[string]interface{}{
		"status":        "ok",
		"understanding": "Add lint CI",
		"area":          ".github/workflows",
		"steps":         []interface{}{"write workflow", "open PR"},
		"verification":  "CI green",
	})
	for _, want := range []string{
		"Approved plan summary",
		"understanding: Add lint CI",
		"area: .github/workflows",
		"write workflow",
		"verification: CI green",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q:\n%s", want, got)
		}
	}
	// Status-only validator output still produces a short approved notice.
	statusOnly := formatPlanGateSummary(map[string]interface{}{"status": "ok"})
	if !strings.Contains(statusOnly, "Plan approved") {
		t.Fatalf("status-only output should still notice approval, got %q", statusOnly)
	}
	// Multiline field values must stay indented under their label.
	multi := formatPlanGateSummary(map[string]interface{}{
		"understanding": "Line one\nLine two\n- not a field",
		"steps":         []interface{}{"step A\ncontinued A", "step B"},
	})
	if !strings.Contains(multi, "- understanding: \n    Line one\n    Line two\n    - not a field") {
		t.Fatalf("multiline understanding not indented:\n%s", multi)
	}
	if !strings.Contains(multi, "  • step A\n    continued A\n  • step B") {
		t.Fatalf("multiline step item not indented:\n%s", multi)
	}
}

func TestPlanGatePassWithRouteDoesNotInjectProceedTurn(t *testing.T) {
	// When gate_result routes to an implement inject, do not also inject
	// planGateProceedContent (that would queue a duplicate agent turn).
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")
	const clawID = "claw-plan-gate-routed"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}
	s.persistPipelineOutput(clawID, "plan_validate", "plan", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"status":"ok"}`,
	})
	factory := &types.FactoryConfig{Name: "plan-routed", PipelineYAML: `
stages:
  - id: plan_validate
    plan_gate: true
    gate:
      output: plan
      pass:
        path: status
        values: [ok]
  - id: implement
    triggers:
      - gate_result:
          stage: plan_validate
          verdict: pass
    on_enter:
      inject: Implement the issue now.
`}
	stage := pipeline.Stage{
		ID:       "plan_validate",
		Label:    "Validate plan",
		PlanGate: true,
		Gate: &pipeline.Gate{
			Output: "plan",
			Pass:   pipeline.GateCondition{Path: "status", Values: []string{"ok"}},
		},
	}
	if _, err := s.runOnEnter(clawID, stage, pipelineContext{Factory: factory}); err != nil {
		t.Fatalf("runOnEnter: %v", err)
	}
	// Proceed text may appear as a delivered notice, not a pending agent inject.
	var pendingProceed int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE claw_id=? AND content=? AND delivered_at IS NULL`,
		clawID, planGateProceedContent,
	).Scan(&pendingProceed); err != nil {
		t.Fatal(err)
	}
	if pendingProceed != 0 {
		t.Fatalf("routed plan_gate must not queue pending proceed inject, got %d", pendingProceed)
	}
	// Notice should be persisted (delivered immediately for dashboard).
	var noticeCount int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE claw_id=? AND content=? AND delivered_at IS NOT NULL`,
		clawID, planGateProceedContent,
	).Scan(&noticeCount); err != nil {
		t.Fatal(err)
	}
	if noticeCount != 1 {
		t.Fatalf("expected delivered proceed notice, got %d", noticeCount)
	}

	deadline := time.Now().Add(testWaitTimeout)
	for s.getPipelineStage(clawID) != "implement" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := s.getPipelineStage(clawID); got != "implement" {
		t.Fatalf("pipeline stage = %q, want implement", got)
	}
	var pendingImplement int
	// The stage is recorded before its on_enter actions run, so wait for the
	// asynchronously routed inject rather than assuming the stage update means
	// the inject has already been persisted.
	deadline = time.Now().Add(testWaitTimeout)
	for time.Now().Before(deadline) {
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM messages WHERE claw_id=? AND content=? AND delivered_at IS NULL`,
			clawID, "Implement the issue now.",
		).Scan(&pendingImplement); err != nil {
			t.Fatal(err)
		}
		if pendingImplement == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pendingImplement != 1 {
		t.Fatalf("destination inject pending count = %d, want 1", pendingImplement)
	}
}

func TestSecondPlanGateStillEvaluatesAfterFirstPass(t *testing.T) {
	// Global freeform-accept must not short-circuit a later plan_gate stage.
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")
	const clawID = "claw-second-plan-gate"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}
	// First plan gate already accepted.
	s.insertSystemMarker(clawID, "test-tenant-id", initialPlanAcceptedMarker)
	s.insertSystemMarker(clawID, "test-tenant-id", planGateAcceptedMarker("plan_validate"))

	// Second plan gate should still evaluate its output (fail path).
	s.persistPipelineOutput(clawID, "plan_review", "plan_review", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"status":"incomplete","reason":"needs more detail"}`,
	})
	stage := pipeline.Stage{
		ID:       "plan_review",
		Label:    "Plan review",
		PlanGate: true,
		Gate: &pipeline.Gate{
			Output:   "plan_review",
			Pass:     pipeline.GateCondition{Path: "status", Values: []string{"ok"}},
			Fail:     pipeline.GateCondition{Path: "status", Values: []string{"incomplete"}},
			Required: true,
		},
	}
	_, err = s.runOnEnter(clawID, stage, pipelineContext{})
	if err == nil {
		t.Fatal("expected required gate failure for second plan_gate, got nil")
	}
	if s.hasSystemMarker(clawID, planGateAcceptedMarker("plan_review")) {
		t.Fatal("second plan_gate must not be marked accepted when it fails")
	}
}

func TestOrdinaryGateDoesNotSkipFreeformPlan(t *testing.T) {
	// Existing installs with validation gates (not plan_gate) keep freeform.
	factory := &types.FactoryConfig{
		Name: "validation-factory",
		PipelineYAML: `
stages:
  - id: entry
    entry: true
    on_enter:
      inject: Start work
  - id: validation
    triggers:
      - message_contains: "[DONE]"
    on_enter:
      run:
        command: "echo '{\"status\":\"clean\"}'"
        output: validation
    gate:
      output: validation
      pass:
        path: status
        values: [clean]
      required: true
`,
	}
	s, db := NewTestServerWithConfig(t, &types.HubConfig{
		Token:     "test-token",
		Factories: []*types.FactoryConfig{factory},
	}, "", "", "")

	const clawID = "claw-validation-gate-only"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, tags, linear_issue_id, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "validation claw", "elasticclaw", "connected",
		`["factory:validation-factory"]`, "AMA-110", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	if s.clawPipelineHasPlanGate(clawID) {
		t.Fatal("validation gate must not count as plan_gate")
	}
	if !s.clawNeedsInitialPlan(clawID) {
		t.Fatal("freeform plan must remain for existing pipelines without plan_gate")
	}
}

func TestPipelineInjectIncludesExactManualTriggerInputs(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-manual-workflow-input"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, tags, template_files, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "jira-AWB-2420", "lexipol", "connected",
		`["workspace:lexipol","workflow:jira-ticket-test","manual-trigger"]`,
		`{"TRIGGER_INPUTS.json":"{\"jira_ticket\":\"AWB-2420\"}"}`, "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID:    "working",
		Label: "Working",
		OnEnter: pipeline.OnEnter{
			Inject: "Use the single manual input `jira_ticket` as the Jira issue to investigate.",
		},
	}
	if !s.transitionPipelineStageWithContext(clawID, stage, pipelineContext{}) {
		t.Fatalf("stage transition returned false")
	}

	rows, err := db.Query(`SELECT content FROM messages WHERE claw_id=? AND role='hub' ORDER BY created_at`, clawID)
	if err != nil {
		t.Fatalf("select hub messages: %v", err)
	}
	defer rows.Close()
	var all []string
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			t.Fatal(err)
		}
		all = append(all, content)
	}
	joined := strings.Join(all, "\n")
	for _, want := range []string{
		"Manual trigger inputs (use these exact values):",
		`"jira_ticket": "AWB-2420"`,
		"Use the single manual input `jira_ticket` as the Jira issue to investigate.",
		"[hub] ▶ Stage: Working",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("pipeline inject missing %q:\n%s", want, joined)
		}
	}
}

func TestGitHubAPIDeleteLabelIgnoresMissingLabel(t *testing.T) {
	var sawDelete bool
	var handlerErr string
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			handlerErr = "method = " + r.Method + ", want DELETE"
			http.Error(w, handlerErr, http.StatusInternalServerError)
			return
		}
		if r.URL.Path != "/repos/elasticclaw/elasticclaw/issues/305/labels/agent-ready" {
			handlerErr = "path = " + r.URL.Path
			http.Error(w, handlerErr, http.StatusInternalServerError)
			return
		}
		sawDelete = true
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Label does not exist","status":"404"}`))
	}))
	t.Cleanup(github.Close)

	if err := githubAPIDeleteLabel(github.URL, "elasticclaw/elasticclaw", 305, "agent-ready", "test-token"); err != nil {
		t.Fatalf("githubAPIDeleteLabel returned error for missing label: %v", err)
	}
	if handlerErr != "" {
		t.Fatal(handlerErr)
	}
	if !sawDelete {
		t.Fatal("test server did not receive DELETE")
	}
}

func TestPersistPipelineOutputStoresAndLoadsJSON(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-output-test"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	result := &pipelineRunResult{
		ExitCode:   0,
		Stdout:     `{"branch":"feat/foo","commit":"abc123"}`,
		Stderr:     "",
		Command:    "git rev-parse HEAD",
		StartedAt:  time.UnixMilli(1_700_000_000_000),
		DurationMs: 42,
	}
	s.persistPipelineOutput(clawID, "stage-1", "git_info", result)
	var spanID, spanKind, status, recordsJSON string
	var duration int64
	if err := db.QueryRow(`SELECT span_id, span_kind, duration_ms, status, records FROM pipeline_outputs WHERE claw_id=? AND output_name=?`, clawID, "git_info").Scan(&spanID, &spanKind, &duration, &status, &recordsJSON); err != nil {
		t.Fatalf("select span metadata: %v", err)
	}
	if spanID == "" || spanKind != "INTERNAL" || duration != 42 || status != "OK" {
		t.Fatalf("unexpected span metadata: %q %q %d %q", spanID, spanKind, duration, status)
	}
	var records []pipelineLogRecord
	if err := json.Unmarshal([]byte(recordsJSON), &records); err != nil {
		t.Fatalf("decode records: %v", err)
	}
	if len(records) != 2 || records[0].Attrs["process.command"] != "git rev-parse HEAD" || records[1].Attrs["process.exit_code"] != float64(0) {
		t.Fatalf("unexpected records: %#v", records)
	}

	// Verify it was stored
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pipeline_outputs WHERE claw_id=?`, clawID).Scan(&count); err != nil {
		t.Fatalf("count outputs: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 output row, got %d", count)
	}

	// Verify load returns parsed JSON
	outputs := s.loadPipelineOutputs(clawID)
	if outputs == nil {
		t.Fatal("loadPipelineOutputs returned nil")
	}
	gitInfo, ok := outputs["git_info"]
	if !ok {
		t.Fatal("expected git_info in outputs")
	}
	if gitInfo["branch"] != "feat/foo" {
		t.Fatalf("expected branch=feat/foo, got %v", gitInfo["branch"])
	}
	if gitInfo["commit"] != "abc123" {
		t.Fatalf("expected commit=abc123, got %v", gitInfo["commit"])
	}
}

func TestPersistPipelineOutputNonJSON(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-output-nonjson"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	result := &pipelineRunResult{
		ExitCode: 0,
		Stdout:   "plain text output",
		Stderr:   "",
	}
	s.persistPipelineOutput(clawID, "stage-1", "plain", result)

	outputs := s.loadPipelineOutputs(clawID)
	if outputs == nil {
		t.Fatal("loadPipelineOutputs returned nil")
	}
	plain, ok := outputs["plain"]
	if !ok {
		t.Fatal("expected plain in outputs")
	}
	// Non-JSON stdout should result in empty parsed_json
	if len(plain) != 0 {
		t.Fatalf("expected empty parsed map for non-JSON, got %v", plain)
	}
}

func TestParsePipelineOutputJSON(t *testing.T) {
	tests := []struct {
		name   string
		stdout string
		want   map[string]interface{}
	}{
		{
			name:   "carriage return progress",
			stdout: "Rebasing (2/6)\rRebasing (3/6)\r{\"status\": \"conflicts\", \"branch\": \"deps/x\"}",
			want:   map[string]interface{}{"status": "conflicts", "branch": "deps/x"},
		},
		{
			name:   "JSON spliced into git push output",
			stdout: " + 93b1c2d...a4f5e6b deps/kots-update-go -> deps/kots-update-go ({\"status\":\"ready\",\"branch\":\"deps/kots-update-go\"}\nforced update)",
			want:   map[string]interface{}{"status": "ready", "branch": "deps/kots-update-go"},
		},
		{
			name:   "plain JSON last line",
			stdout: "git status\n{\"status\":\"ready\"}\n",
			want:   map[string]interface{}{"status": "ready"},
		},
		{
			name:   "braces and escapes inside strings",
			stdout: `progress {"message":"} \" { \\"} done`,
			want:   map[string]interface{}{"message": "} \" { \\"},
		},
		{
			name:   "last object in segment wins",
			stdout: `progress {"status":"old"} then {"status":"ready"} done`,
			want:   map[string]interface{}{"status": "ready"},
		},
		{
			name:   "later segment wins",
			stdout: "{\"status\":\"old\"}\rprogress {\"status\":\"ready\"}\nfinished",
			want:   map[string]interface{}{"status": "ready"},
		},
		{
			name:   "Windows line endings",
			stdout: "progress\r\n{\"status\":\"ready\"}\r\n",
			want:   map[string]interface{}{"status": "ready"},
		},
		{
			name:   "whole output takes precedence",
			stdout: "{\n\"result\":\n{\"status\":\"ready\"}\n}",
			want:   map[string]interface{}{"result": map[string]interface{}{"status": "ready"}},
		},
		{
			name:   "nested object",
			stdout: `progress {"result":{"status":"ready"}} done`,
			want:   map[string]interface{}{"result": map[string]interface{}{"status": "ready"}},
		},
		{
			name:   "array mixed with progress does not override earlier result",
			stdout: "{\"status\":\"conflicts\"}\nprogress [{\"status\":\"ready\"}]\n",
			want:   map[string]interface{}{"status": "conflicts"},
		},
		{
			name:   "array after object in same segment",
			stdout: `progress {"status":"conflicts"} [{"status":"ready"}] done`,
			want:   map[string]interface{}{"status": "conflicts"},
		},
		{
			name:   "bracketed progress before object",
			stdout: `[3/6] rebasing {"status":"ready"}`,
			want:   map[string]interface{}{"status": "ready"},
		},
		{name: "array-only segment mixed with progress", stdout: `progress [{"status":"ready"}] done`},
		{name: "object after unclosed array", stdout: `progress [{"status":"ready"}`},
		{name: "no JSON", stdout: "Rebasing (2/6)\rfinished\n"},
		{name: "invalid last object", stdout: `{"status":"old"} {invalid}`},
		{name: "unbalanced object", stdout: `progress {"status":"ready"`},
		{name: "array", stdout: `[{"status":"ready"}]`},
		{name: "multiline array", stdout: "[\n{\"status\":\"ready\"}\n]"},
		{name: "string", stdout: `"ready"`},
		{name: "number", stdout: `42`},
		{name: "boolean", stdout: `true`},
		{name: "null", stdout: `null`},
		{name: "empty output"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parsePipelineOutputJSON(tt.stdout)
			if ok != (tt.want != nil) || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parsePipelineOutputJSON() = (%v, %v), want (%v, %v)", got, ok, tt.want, tt.want != nil)
			}
		})
	}
}

func TestParsePipelineOutputJSONUsesLastJSONLine(t *testing.T) {
	stdout := `$ git rev-parse --is-inside-work-tree
$ git status --porcelain
{"reason": "next_mobile matches main", "source_dir": "/home/daytona/.openclaw/workspace/next_mobile", "status": "skipped"}
`
	parsed, ok := parsePipelineOutputJSON(stdout)
	if !ok {
		t.Fatal("expected noisy stdout with final JSON line to parse")
	}
	if parsed["status"] != "skipped" {
		t.Fatalf("status = %v, want skipped", parsed["status"])
	}
	if parsed["reason"] != "next_mobile matches main" {
		t.Fatalf("reason = %v, want next_mobile matches main", parsed["reason"])
	}
}

func TestPersistPipelineOutputNoisyJSON(t *testing.T) {
	s, _ := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-output-noisy-json"
	_, err := s.db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	s.persistPipelineOutput(clawID, "stage-1", "android_validation", &pipelineRunResult{
		ExitCode: 0,
		Stdout: `$ git status --porcelain
{"status":"skipped","reason":"next_mobile matches main"}`,
	})

	outputs := s.loadPipelineOutputs(clawID)
	validation, ok := outputs["android_validation"]
	if !ok {
		t.Fatal("expected android_validation in outputs")
	}
	if validation["status"] != "skipped" {
		t.Fatalf("status = %v, want skipped", validation["status"])
	}
}

func TestPersistPipelineOutputOverwrite(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-output-overwrite"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// First write
	s.persistPipelineOutput(clawID, "stage-1", "version", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"v":"1.0.0"}`,
	})

	// Second write with same output name — should overwrite
	s.persistPipelineOutput(clawID, "stage-2", "version", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"v":"2.0.0"}`,
	})

	outputs := s.loadPipelineOutputs(clawID)
	if outputs == nil {
		t.Fatal("loadPipelineOutputs returned nil")
	}
	version, ok := outputs["version"]
	if !ok {
		t.Fatal("expected version in outputs")
	}
	if version["v"] != "2.0.0" {
		t.Fatalf("expected v=2.0.0 after overwrite, got %v", version["v"])
	}

	// Verify only one row
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pipeline_outputs WHERE claw_id=?`, clawID).Scan(&count); err != nil {
		t.Fatalf("count outputs: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 output row after overwrite, got %d", count)
	}
}

func TestValidateScriptCommandBlocksTraversal(t *testing.T) {
	cases := []struct {
		name    string
		cmd     string
		wantErr bool
	}{
		{"normal script", "python scripts/analyze.py", false},
		{"script with args", "bash scripts/deploy.sh --env=prod", false},
		{"path traversal scripts/..", "python scripts/../etc/passwd", true},
		{"scripts/.. traversal deep", "bash scripts/../../etc/shadow", true},
		{"direct traversal", "cat ../../.ssh/id_rsa", true},
		{"traversal with slash", "cat ../config.yaml", true},
		{"empty command", "", false},
		{"absolute path", "/bin/ls", false},
		{"flag with dot", "python -m ..module", true}, // flag values with .. are still rejected
		{"script in subdir", "python scripts/utils/helper.py", false},
		{"flag value traversal", "sometool --file ../../.ssh/id_rsa", true},
		{"module flag value traversal", "python -m ../../evil.py", true},
		{"inline flag value traversal", "sometool --output=../../.ssh/id_rsa", true},
		{"inline flag safe", "sometool --output=results.json", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateScriptCommand(tc.cmd)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for %q, got nil", tc.cmd)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.cmd, err)
			}
		})
	}
}

func TestInjectTemplateDataMergesOutputs(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-template-outputs"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Store an output
	s.persistPipelineOutput(clawID, "stage-1", "build_info", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"status":"success","duration":"45s"}`,
	})

	// Build template data
	baseData := map[string]interface{}{
		"Issue": map[string]string{"Title": "Test Issue"},
	}
	data := s.injectTemplateData(clawID, baseData)

	// Should be a map with both Issue and Outputs
	m, ok := data.(map[string]interface{})
	if !ok {
		t.Fatalf("expected map[string]interface{}, got %T", data)
	}

	if _, ok := m["Issue"]; !ok {
		t.Fatal("expected Issue key in merged data")
	}

	outputs, ok := m["Outputs"].(map[string]map[string]interface{})
	if !ok {
		t.Fatalf("expected Outputs map, got %T", m["Outputs"])
	}

	buildInfo, ok := outputs["build_info"]
	if !ok {
		t.Fatal("expected build_info in outputs")
	}
	if buildInfo["status"] != "success" {
		t.Fatalf("expected status=success, got %v", buildInfo["status"])
	}
}

func TestInjectRendersOutputsWithoutIssue(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-cron-outputs"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "cron claw", "elasticclaw", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Persist output from a prior run so a cron/manual stage can reference it.
	s.persistPipelineOutput(clawID, "prepare", "branch_prep", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"status":"ready","branch":"deps/ec2-update-go","base_branch":"main"}`,
	})

	stage := pipeline.Stage{
		ID:    "use_output",
		Label: "Use Output",
		OnEnter: pipeline.OnEnter{
			Inject: "Status: {{ .Outputs.branch_prep.status }}\nBranch: {{ .Outputs.branch_prep.branch }}",
		},
	}

	delivered, err := s.runOnEnter(clawID, stage, pipelineContext{})
	if err != nil {
		t.Fatalf("runOnEnter: %v", err)
	}
	if !delivered {
		t.Fatalf("expected inject to be delivered")
	}

	want := "Status: ready\nBranch: deps/ec2-update-go"
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=? AND content=?`, clawID, want).Scan(&count); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 rendered inject message with %q, got %d", want, count)
	}
}

func TestTransitionPipelineStageConcurrentCallsRunOnEnterOnce(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-concurrent-stage"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "MAR-56", "elasticclaw", "connected", "working",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID:    "pr_opened",
		Label: "PR Opened",
		OnEnter: pipeline.OnEnter{
			Inject: "PR created. Watch for CI results and review comments.",
		},
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	transitionCount := 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.transitionPipelineStageWithContext(clawID, stage, pipelineContext{}) {
				mu.Lock()
				transitionCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if transitionCount != 1 {
		t.Fatalf("concurrent stage transitions returned true %d times, want 1", transitionCount)
	}

	// Stage banner notice + on_enter inject (exactly once despite concurrent callers).
	var messageCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=?`, clawID).Scan(&messageCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if messageCount != 2 {
		t.Fatalf("concurrent stage transitions wrote %d messages, want 2 (stage banner + inject)", messageCount)
	}
	var injectCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=? AND content=?`, clawID, stage.OnEnter.Inject).Scan(&injectCount); err != nil {
		t.Fatalf("count inject: %v", err)
	}
	if injectCount != 1 {
		t.Fatalf("on_enter inject count = %d, want 1", injectCount)
	}
	if got := s.getPipelineStage(clawID); got != "pr_opened" {
		t.Fatalf("pipeline stage = %q, want pr_opened", got)
	}
}

func TestTerminalPipelineFailureStageMarksWorkflowRunFailed(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")
	s.cronScheduler = newCronScheduler(s)

	const clawID = "claw-terminal-failure"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "workflow claw", "elasticclaw", "connected", "validation",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}
	_, err = db.Exec(
		`INSERT INTO workflow_runs(id, tenant_id, workflow_name, workspace_name, trigger_type, status, claw_id, run_context, started_at, created_at)
		 VALUES(?,?,?,?,?,?,?,?,datetime('now'),datetime('now'))`,
		"run-terminal-failure", "test-tenant-id", "nightly", "engineering", "cron", "running", clawID, "{}",
	)
	if err != nil {
		t.Fatalf("insert workflow run: %v", err)
	}

	stage := pipeline.Stage{
		ID:       "failed",
		Label:    "Failed",
		Terminal: true,
		Triggers: []pipeline.Trigger{{
			GateResult: &pipeline.GateResultTrigger{
				Stage:   "validation",
				Verdict: "fail",
			},
		}},
	}
	if !s.transitionPipelineStageWithContext(clawID, stage, pipelineContext{}) {
		t.Fatalf("terminal stage transition returned false")
	}

	var status, result string
	if err := db.QueryRow(`SELECT status, result FROM workflow_runs WHERE id=?`, "run-terminal-failure").Scan(&status, &result); err != nil {
		t.Fatalf("select workflow run: %v", err)
	}
	if status != "failed" {
		t.Fatalf("workflow run status = %q, want failed (result=%q)", status, result)
	}
	if result != "pipeline terminal stage failed" {
		t.Fatalf("workflow run result = %q, want pipeline terminal stage failed", result)
	}
}

func TestNonTerminalPipelineOnEnterFailureMarksWorkflowRunFailed(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")
	s.cronScheduler = newCronScheduler(s)
	const clawID = "claw-nonterminal-failure"
	_, err := db.Exec(`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`, clawID, "test-tenant-id", "workflow claw", "elasticclaw", "connected")
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}
	_, err = db.Exec(`INSERT INTO workflow_runs(id, tenant_id, workflow_name, workspace_name, trigger_type, status, claw_id, run_context, started_at, created_at) VALUES(?,?,?,?,?,?,?,?,datetime('now'),datetime('now'))`, "run-nonterminal-failure", "test-tenant-id", "nightly", "engineering", "cron", "running", clawID, "{}")
	if err != nil {
		t.Fatalf("insert workflow run: %v", err)
	}

	stage := pipeline.Stage{ID: "validate", OnEnter: pipeline.OnEnter{Judge: pipeline.JudgeAction{Instructions: "review", Inputs: []pipeline.JudgeInput{pipeline.JudgeInputIssue}}}}
	if !s.transitionPipelineStageWithContext(clawID, stage, pipelineContext{}) {
		t.Fatal("transition returned false")
	}
	var clawStatus, runStatus string
	if err := db.QueryRow(`SELECT status FROM claws WHERE id=?`, clawID).Scan(&clawStatus); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT status FROM workflow_runs WHERE id=?`, "run-nonterminal-failure").Scan(&runStatus); err != nil {
		t.Fatal(err)
	}
	if clawStatus != "error" || runStatus != "failed" {
		t.Fatalf("statuses = claw %q, run %q; want error, failed", clawStatus, runStatus)
	}
}

func TestGateErrorWithoutRouteMarksWorkflowRunFailed(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")
	s.cronScheduler = newCronScheduler(s)
	const clawID = "claw-gate-error-no-route"
	_, err := db.Exec(`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`, clawID, "test-tenant-id", "workflow claw", "elasticclaw", "connected")
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO workflow_runs(id, tenant_id, workflow_name, workspace_name, trigger_type, status, claw_id, run_context, started_at, created_at) VALUES(?,?,?,?,?,?,?,?,datetime('now'),datetime('now'))`, "run-gate-error", "test-tenant-id", "nightly", "engineering", "cron", "running", clawID, "{}")
	if err != nil {
		t.Fatal(err)
	}
	factory := &types.FactoryConfig{Name: "gate-no-route", PipelineYAML: "stages:\n  - id: validate\n    entry: true\n"}
	s.autoTransitionAfterGate(clawID, "validate", "error", pipelineContext{Factory: factory}, "output was malformed")
	var clawStatus, runStatus string
	_ = db.QueryRow(`SELECT status FROM claws WHERE id=?`, clawID).Scan(&clawStatus)
	_ = db.QueryRow(`SELECT status FROM workflow_runs WHERE id=?`, "run-gate-error").Scan(&runStatus)
	if clawStatus != "error" || runStatus != "failed" {
		t.Fatalf("statuses = claw %q, run %q; want error, failed", clawStatus, runStatus)
	}
}

func TestGateErrorRouteTransitions(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")
	const clawID = "claw-gate-error-route"
	_, err := db.Exec(`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`, clawID, "test-tenant-id", "workflow claw", "elasticclaw", "connected", "validate")
	if err != nil {
		t.Fatal(err)
	}
	factory := &types.FactoryConfig{Name: "gate-error-route", PipelineYAML: "stages:\n  - id: validate\n    entry: true\n  - id: recover\n    triggers:\n      - gate_result:\n          stage: validate\n          verdict: error\n"}
	s.autoTransitionAfterGate(clawID, "validate", "error", pipelineContext{Factory: factory}, "output was malformed")
	if got := s.getPipelineStage(clawID); got != "recover" {
		t.Fatalf("stage = %q, want recover", got)
	}
}

func TestParseJudgeResponseValid(t *testing.T) {
	raw := `{"verdict":"pass","summary":"Looks good","findings":[],"required_fixes":[]}`
	result, err := parseJudgeResponse(raw)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if result.Verdict != "pass" {
		t.Fatalf("verdict = %q, want pass", result.Verdict)
	}
	if result.Summary != "Looks good" {
		t.Fatalf("summary = %q", result.Summary)
	}
}

func TestParseJudgeResponseFail(t *testing.T) {
	raw := `{"verdict":"fail","summary":"Issues found","findings":[{"file":"main.go","line":"42","comment":"nil pointer","severity":"high"}],"required_fixes":["fix nil pointer"]}`
	result, err := parseJudgeResponse(raw)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if result.Verdict != "fail" {
		t.Fatalf("verdict = %q, want fail", result.Verdict)
	}
	if len(result.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %d", len(result.Findings))
	}
	if result.Findings[0].File != "main.go" {
		t.Fatalf("finding.file = %q", result.Findings[0].File)
	}
	if len(result.RequiredFixes) != 1 {
		t.Fatalf("expected 1 required fix, got %d", len(result.RequiredFixes))
	}
}

func TestParseJudgeResponseWithMarkdownFences(t *testing.T) {
	raw := "```json\n{\"verdict\":\"pass\",\"summary\":\"Good\",\"findings\":[],\"required_fixes\":[]}\n```"
	result, err := parseJudgeResponse(raw)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if result.Verdict != "pass" {
		t.Fatalf("verdict = %q, want pass", result.Verdict)
	}
}

func TestParseJudgeResponseWithTrailingText(t *testing.T) {
	// LLM may add trailing text after the JSON object
	raw := `{"verdict":"pass","summary":"Looks good"} Some trailing text here`
	result, err := parseJudgeResponse(raw)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if result.Verdict != "pass" {
		t.Fatalf("verdict = %q, want pass", result.Verdict)
	}
	if result.Summary != "Looks good" {
		t.Fatalf("summary = %q, want Looks good", result.Summary)
	}
}

func TestParseJudgeResponseWithNestedBraces(t *testing.T) {
	// Nested braces in strings should not confuse the parser
	raw := `{"verdict":"pass","summary":"Check {nested} braces","findings":[]}`
	result, err := parseJudgeResponse(raw)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if result.Verdict != "pass" {
		t.Fatalf("verdict = %q, want pass", result.Verdict)
	}
	if result.Summary != "Check {nested} braces" {
		t.Fatalf("summary = %q", result.Summary)
	}
}

func TestParseJudgeResponseWithEscapedQuotes(t *testing.T) {
	// Escaped quotes should not confuse the parser
	raw := `{"verdict":"pass","summary":"It said \"hello\"","findings":[]}`
	result, err := parseJudgeResponse(raw)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if result.Verdict != "pass" {
		t.Fatalf("verdict = %q, want pass", result.Verdict)
	}
	if result.Summary != `It said "hello"` {
		t.Fatalf("summary = %q", result.Summary)
	}
}

func TestParseJudgeResponseMissingVerdict(t *testing.T) {
	raw := `{"summary":"No verdict"}`
	_, err := parseJudgeResponse(raw)
	if err == nil {
		t.Fatal("expected error for missing verdict")
	}
}

func TestParseJudgeResponseInvalidVerdict(t *testing.T) {
	raw := `{"verdict":"maybe","summary":"Unclear"}`
	_, err := parseJudgeResponse(raw)
	if err == nil {
		t.Fatal("expected error for invalid verdict")
	}
}

func TestJudgeTimeoutDefault(t *testing.T) {
	if d := judgeTimeout(""); d != 2*time.Minute {
		t.Fatalf("default timeout = %v, want 2m", d)
	}
}

func TestJudgeTimeoutCustom(t *testing.T) {
	if d := judgeTimeout("5m"); d != 5*time.Minute {
		t.Fatalf("custom timeout = %v, want 5m", d)
	}
}

func TestJudgeTimeoutInvalid(t *testing.T) {
	if d := judgeTimeout("invalid"); d != 2*time.Minute {
		t.Fatalf("invalid timeout fallback = %v, want 2m", d)
	}
}

func TestTruncateString(t *testing.T) {
	if truncateString("hello", 10) != "hello" {
		t.Fatal("short string should not be truncated")
	}
	if truncateString("hello world", 5) != "hello..." {
		t.Fatalf("truncated = %q", truncateString("hello world", 5))
	}
}

func TestRunOnEnterJudgeBlocksOnFail(t *testing.T) {
	// This test verifies that when a judge stage fails and continue_on_error=false,
	// runOnEnter returns early and does not process subsequent actions.
	// We can't easily mock the LLM call, so we test the parsing and timeout
	// functions directly above. The integration with runOnEnter is tested
	// via the judge action being present in the stage and the flow logic.
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-judge-block"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Insert a test output for the judge to reference
	s.persistPipelineOutput(clawID, "test-stage", "test_output", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   "PASS\nok  github.com/elasticclaw/elasticclaw/pkg/hub\t0.042s",
	})

	// Verify the output is stored
	outputs := s.loadPipelineOutputs(clawID)
	if outputs == nil {
		t.Fatal("expected outputs")
	}
	if _, ok := outputs["test_output"]; !ok {
		t.Fatal("expected test_output in outputs")
	}

	// Verify judge stage with required verdict would be processed
	stage := pipeline.Stage{
		ID:    "review",
		Label: "Review",
		OnEnter: pipeline.OnEnter{
			Judge: pipeline.JudgeAction{
				Instructions: "Review the code",
				Inputs:       []pipeline.JudgeInput{pipeline.JudgeInputIssue},
				Require:      pipeline.JudgeRequire{Verdict: "pass"},
				Output:       "review_result",
			},
			Inject: "Continue to PR",
		},
	}

	// The judge will fail because no LLM keys are configured, and
	// continue_on_error=false, so runOnEnter should return early.
	// We verify this by checking that no inject message was sent.
	s.runOnEnter(clawID, stage, pipelineContext{})

	var messageCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=?`, clawID).Scan(&messageCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	// Should have 2 messages: judge start notice + judge error. Inject should NOT appear.
	if messageCount != 2 {
		t.Fatalf("expected 2 messages (judge start notice + judge error), got %d", messageCount)
	}
}

func TestRunOnEnterJudgeContinueOnError(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-judge-continue"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID:    "review",
		Label: "Review",
		OnEnter: pipeline.OnEnter{
			Judge: pipeline.JudgeAction{
				Instructions:    "Review the code",
				Inputs:          []pipeline.JudgeInput{pipeline.JudgeInputIssue},
				Require:         pipeline.JudgeRequire{Verdict: "pass"},
				Output:          "review_result",
				ContinueOnError: true,
			},
			Inject: "Continue to PR",
		},
	}

	s.runOnEnter(clawID, stage, pipelineContext{})

	var messageCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=?`, clawID).Scan(&messageCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	// Should have 3 messages: judge start notice + judge error + inject message (because continue_on_error=true)
	if messageCount != 3 {
		t.Fatalf("expected 3 messages (judge start notice + judge error + inject), got %d", messageCount)
	}
}

func TestRunOnEnterRunCommandLogsAndInjectsOnSuccess(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{
		Token:     "test-token",
		ClawToken: "test-claw-token",
		Providers: map[string]types.ProviderConfig{
			"noop": {Type: "noop"},
		},
	}, "", "", "")

	const clawID = "claw-run-success"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, provider, provider_id, created_at) VALUES(?,?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "elasticclaw", "connected", "noop", "noop-id",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID:    "build",
		Label: "Build",
		OnEnter: pipeline.OnEnter{
			Run: pipeline.RunAction{
				Command: "echo hello",
			},
			Inject: "Continue after build",
		},
	}

	_, err = s.runOnEnter(clawID, stage, pipelineContext{})
	if err != nil {
		t.Fatalf("expected runOnEnter to succeed, got error: %v", err)
	}

	var messageCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=?`, clawID).Scan(&messageCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if messageCount != 3 {
		t.Fatalf("expected 3 messages (run start notice + run completion + inject), got %d", messageCount)
	}
}

func TestRunOnEnterDependencyUpdatesStopsOnError(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{
		Token:     "test-token",
		ClawToken: "test-claw-token",
		Providers: map[string]types.ProviderConfig{
			"failing": {Type: "failing"},
		},
	}, "", "", "")

	const clawID = "claw-deps-stop"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, provider, provider_id, created_at) VALUES(?,?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "elasticclaw", "connected", "failing", "failing-id",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID:    "deps",
		Label: "Dependency Updates",
		OnEnter: pipeline.OnEnter{
			DependencyUpdates: pipeline.DependencyUpdatesAction{
				Enabled: true,
			},
			Inject: "Continue after deps",
		},
	}

	_, err = s.runOnEnter(clawID, stage, pipelineContext{})
	if err == nil {
		t.Fatal("expected runOnEnter to return error when dependency updates fail and continue_on_error=false")
	}

	var messageCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=?`, clawID).Scan(&messageCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	// Should have 2 messages: deps start notice + deps error. Inject message should NOT appear because the stage aborted.
	if messageCount != 2 {
		t.Fatalf("expected 2 messages (deps start notice + deps error), got %d", messageCount)
	}
}

func TestRunOnEnterDependencyUpdatesContinueOnError(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{
		Token:     "test-token",
		ClawToken: "test-claw-token",
		Providers: map[string]types.ProviderConfig{
			"failing": {Type: "failing"},
		},
	}, "", "", "")

	const clawID = "claw-deps-continue"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, provider, provider_id, created_at) VALUES(?,?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "elasticclaw", "connected", "failing", "failing-id",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID:    "deps",
		Label: "Dependency Updates",
		OnEnter: pipeline.OnEnter{
			DependencyUpdates: pipeline.DependencyUpdatesAction{
				Enabled:         true,
				ContinueOnError: true,
			},
			Inject: "Continue after deps",
		},
	}

	_, err = s.runOnEnter(clawID, stage, pipelineContext{})
	if err != nil {
		t.Fatalf("expected runOnEnter to continue when continue_on_error=true, got error: %v", err)
	}

	var messageCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=?`, clawID).Scan(&messageCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	// Should have 3 messages: deps start notice + deps warning + inject message (because continue_on_error=true).
	if messageCount != 3 {
		t.Fatalf("expected 3 messages (deps start notice + deps warning + inject), got %d", messageCount)
	}
}

func TestRunOnEnterDependencyUpdatesLogsAndInjectsOnSuccess(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{
		Token:     "test-token",
		ClawToken: "test-claw-token",
		Providers: map[string]types.ProviderConfig{
			"noop": {Type: "noop"},
		},
	}, "", "", "")

	const clawID = "claw-deps-success"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, provider, provider_id, created_at) VALUES(?,?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "elasticclaw", "connected", "noop", "noop-id",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID:    "deps",
		Label: "Dependency Updates",
		OnEnter: pipeline.OnEnter{
			DependencyUpdates: pipeline.DependencyUpdatesAction{
				Enabled: true,
			},
			Inject: "Continue after deps",
		},
	}

	_, err = s.runOnEnter(clawID, stage, pipelineContext{})
	if err != nil {
		t.Fatalf("expected runOnEnter to succeed, got error: %v", err)
	}

	var messageCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=?`, clawID).Scan(&messageCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if messageCount != 3 {
		t.Fatalf("expected 3 messages (deps start notice + deps summary + inject), got %d", messageCount)
	}
}

func TestAutoTransitionAfterJudge(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-auto-judge"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "review",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// autoTransitionAfterJudge with no pipeline context should do nothing
	s.autoTransitionAfterJudge(clawID, "pass", pipelineContext{})

	// Stage should remain "review" since no pipeline was configured
	var stage string
	if err := db.QueryRow(`SELECT pipeline_stage FROM claws WHERE id=?`, clawID).Scan(&stage); err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if stage != "review" {
		t.Fatalf("stage = %q, want review", stage)
	}
}

func TestEvaluateGatePass(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-gate-pass"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Store a test output
	s.persistPipelineOutput(clawID, "test-stage", "build_info", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"status":"passed","duration":"45s"}`,
	})

	gate := &pipeline.Gate{
		Output: "build_info",
		Pass: pipeline.GateCondition{
			Path:   "status",
			Values: []string{"passed", "skipped"},
		},
		Fail: pipeline.GateCondition{
			Path:   "status",
			Values: []string{"failed", "error"},
		},
		Required: true,
	}

	result := s.evaluateGate(clawID, "test-stage", gate)
	if result.Verdict != "pass" {
		t.Fatalf("verdict = %q, want pass", result.Verdict)
	}
	if result.MatchedPath != "status" {
		t.Fatalf("matched_path = %q, want status", result.MatchedPath)
	}
	if result.MatchedValue != "passed" {
		t.Fatalf("matched_value = %q, want passed", result.MatchedValue)
	}

	// Verify persisted in DB
	var verdict string
	if err := db.QueryRow(`SELECT verdict FROM pipeline_gate_results WHERE claw_id=? AND stage_id=?`, clawID, "test-stage").Scan(&verdict); err != nil {
		t.Fatalf("select gate result: %v", err)
	}
	if verdict != "pass" {
		t.Fatalf("db verdict = %q, want pass", verdict)
	}
}

func TestEvaluateGateFail(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-gate-fail"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	s.persistPipelineOutput(clawID, "test-stage", "build_info", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"status":"failed","error":"compile error"}`,
	})

	gate := &pipeline.Gate{
		Output: "build_info",
		Pass: pipeline.GateCondition{
			Path:   "status",
			Values: []string{"passed", "skipped"},
		},
		Fail: pipeline.GateCondition{
			Path:   "status",
			Values: []string{"failed", "error"},
		},
		Required: true,
	}

	result := s.evaluateGate(clawID, "test-stage", gate)
	if result.Verdict != "fail" {
		t.Fatalf("verdict = %q, want fail", result.Verdict)
	}
	if result.MatchedPath != "status" {
		t.Fatalf("matched_path = %q, want status", result.MatchedPath)
	}
	if result.MatchedValue != "failed" {
		t.Fatalf("matched_value = %q, want failed", result.MatchedValue)
	}

	var verdict string
	if err := db.QueryRow(`SELECT verdict FROM pipeline_gate_results WHERE claw_id=? AND stage_id=?`, clawID, "test-stage").Scan(&verdict); err != nil {
		t.Fatalf("select gate result: %v", err)
	}
	if verdict != "fail" {
		t.Fatalf("db verdict = %q, want fail", verdict)
	}
	var recordsJSON string
	if err := db.QueryRow(`SELECT records FROM pipeline_outputs WHERE claw_id=? AND output_name=?`, clawID, "build_info").Scan(&recordsJSON); err != nil {
		t.Fatalf("select output records: %v", err)
	}
	var records []pipelineLogRecord
	if err := json.Unmarshal([]byte(recordsJSON), &records); err != nil {
		t.Fatalf("decode output records: %v", err)
	}
	if len(records) != 1 || records[0].Sev != "ERROR" || records[0].Attrs["gate.verdict"] != "fail" {
		t.Fatalf("gate failure record = %#v", records)
	}
}

func TestRecordPipelineFailureRecord(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")
	const clawID = "claw-provision-failure"
	if _, err := db.Exec(`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`, clawID, "test-tenant-id", "test", "base", "error"); err != nil {
		t.Fatalf("insert claw: %v", err)
	}
	s.recordPipelineFailureRecord(clawID, "provision", "provision", "FATAL", "provider unavailable", map[string]interface{}{"error.type": "provision_failed"})
	var status, recordsJSON string
	var exitCode int
	if err := db.QueryRow(`SELECT exit_code, status, records FROM pipeline_outputs WHERE claw_id=? AND output_name='provision'`, clawID).Scan(&exitCode, &status, &recordsJSON); err != nil {
		t.Fatalf("select failure output: %v", err)
	}
	var records []pipelineLogRecord
	if err := json.Unmarshal([]byte(recordsJSON), &records); err != nil {
		t.Fatalf("decode failure records: %v", err)
	}
	if exitCode != 1 || status != "ERROR" || len(records) != 1 || records[0].Sev != "FATAL" || records[0].Attrs["error.type"] != "provision_failed" {
		t.Fatalf("unexpected failure output: exit=%d status=%s records=%#v", exitCode, status, records)
	}
}

func TestEvaluateGateSkippedAsPass(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-gate-skipped"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// No output stored — output is missing
	gate := &pipeline.Gate{
		Output:             "missing_output",
		TreatSkippedAsPass: true,
	}

	result := s.evaluateGate(clawID, "test-stage", gate)
	if result.Verdict != "skipped" {
		t.Fatalf("verdict = %q, want skipped", result.Verdict)
	}

	var verdict string
	if err := db.QueryRow(`SELECT verdict FROM pipeline_gate_results WHERE claw_id=? AND stage_id=?`, clawID, "test-stage").Scan(&verdict); err != nil {
		t.Fatalf("select gate result: %v", err)
	}
	if verdict != "skipped" {
		t.Fatalf("db verdict = %q, want skipped", verdict)
	}
}

func TestEvaluateGateErrorNoMatch(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-gate-error"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	s.persistPipelineOutput(clawID, "test-stage", "build_info", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"status":"unknown"}`,
	})

	gate := &pipeline.Gate{
		Output: "build_info",
		Pass: pipeline.GateCondition{
			Path:   "status",
			Values: []string{"passed"},
		},
		Fail: pipeline.GateCondition{
			Path:   "status",
			Values: []string{"failed"},
		},
	}

	result := s.evaluateGate(clawID, "test-stage", gate)
	if result.Verdict != "error" {
		t.Fatalf("verdict = %q, want error", result.Verdict)
	}

	var verdict string
	if err := db.QueryRow(`SELECT verdict FROM pipeline_gate_results WHERE claw_id=? AND stage_id=?`, clawID, "test-stage").Scan(&verdict); err != nil {
		t.Fatalf("select gate result: %v", err)
	}
	if verdict != "error" {
		t.Fatalf("db verdict = %q, want error", verdict)
	}
}

func TestHasFailedRequiredGate(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-required-gate"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	if s.hasFailedRequiredGate(clawID) {
		t.Fatal("expected no failed required gate initially")
	}

	// Insert a failed required gate
	_, err = db.Exec(`
		INSERT INTO pipeline_gate_results(claw_id, stage_id, output_name, verdict, matched_path, matched_value, required, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		clawID, "test-stage", "build_info", "fail", "status", "failed", 1, time.Now().UTC())
	if err != nil {
		t.Fatalf("insert gate result: %v", err)
	}

	if !s.hasFailedRequiredGate(clawID) {
		t.Fatal("expected failed required gate")
	}

	// Insert an error verdict required gate — should also block
	_, err = db.Exec(`
		INSERT INTO pipeline_gate_results(claw_id, stage_id, output_name, verdict, matched_path, matched_value, required, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		clawID, "test-stage-2", "build_info", "error", "", "", 1, time.Now().UTC())
	if err != nil {
		t.Fatalf("insert gate result: %v", err)
	}
	if !s.hasFailedRequiredGate(clawID) {
		t.Fatal("expected failed required gate for error verdict")
	}
}

func TestLoadGateResult(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-load-gate"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// No gate result yet
	if s.loadGateResult(clawID, "test-stage") != nil {
		t.Fatal("expected nil for missing gate result")
	}

	_, err = db.Exec(`
		INSERT INTO pipeline_gate_results(claw_id, stage_id, output_name, verdict, matched_path, matched_value, required, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		clawID, "test-stage", "build_info", "pass", "status", "passed", 1, time.Now().UTC())
	if err != nil {
		t.Fatalf("insert gate result: %v", err)
	}

	result := s.loadGateResult(clawID, "test-stage")
	if result == nil {
		t.Fatal("expected gate result")
	}
	if result.Verdict != "pass" {
		t.Fatalf("verdict = %q, want pass", result.Verdict)
	}
	if result.MatchedPath != "status" {
		t.Fatalf("matched_path = %q, want status", result.MatchedPath)
	}
	if result.MatchedValue != "passed" {
		t.Fatalf("matched_value = %q, want passed", result.MatchedValue)
	}
}

func TestCheckPipelineMessageTriggersOutputMatches(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-output-matches-trigger"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, tags, created_at) VALUES(?,?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "", `["factory:test-factory"]`,
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Store a pipeline output that should match the output_matches trigger
	s.persistPipelineOutput(clawID, "build-stage", "build_info", &pipelineRunResult{
		ExitCode: 0,
		Stdout:   `{"status":"success","duration":"45s"}`,
	})

	// Create a factory with a pipeline that has an output_matches trigger
	factory := &types.FactoryConfig{
		Name:     "test-factory",
		Template: "base",
		PipelineYAML: `
stages:
  - id: working
    label: "Working"
    entry: true
    on_enter:
      inject: "Start working"
  - id: pr_ready
    label: "PR Ready"
    triggers:
      - output_matches:
          output: build_info
          path: status
          any_of:
            - success
            - passed
    on_enter:
      inject: "Build succeeded, create PR"
`,
	}

	// Set the factory on the server config
	s.hubCfg.Factories = []*types.FactoryConfig{factory}

	// The claw should transition from working to pr_ready because build_info.status == "success"
	// First, set the claw to the working stage
	_, err = db.Exec(`UPDATE claws SET pipeline_stage='working' WHERE id=?`, clawID)
	if err != nil {
		t.Fatalf("update stage: %v", err)
	}

	// Now check triggers — this should find the output_matches trigger and transition
	// We need to call checkPipelineMessageTriggers with a message that doesn't match message_contains
	// so it falls through to output_matches
	transitioned := s.checkPipelineMessageTriggers(clawID, "some random message that doesn't match anything")
	if !transitioned {
		t.Fatal("expected output_matches trigger to transition the stage")
	}

	// Verify the stage transitioned
	var stage string
	if err := db.QueryRow(`SELECT pipeline_stage FROM claws WHERE id=?`, clawID).Scan(&stage); err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if stage != "pr_ready" {
		t.Fatalf("stage = %q, want pr_ready", stage)
	}
}

func TestGateEvaluatesNonzeroExitWithValidJSON(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-gate-nonzero"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Simulate a run that exited nonzero but still emitted valid JSON
	result := &pipelineRunResult{
		ExitCode: 1, // nonzero exit — but valid JSON output
		Stdout:   `{"status":"failed","reason":"CodeBuild failed"}`,
		Stderr:   "exit status 1",
	}
	s.persistPipelineOutput(clawID, "validate", "android_validation", result)

	gate := &pipeline.Gate{
		Output: "android_validation",
		Pass: pipeline.GateCondition{
			Path:   "status",
			Values: []string{"passed", "skipped"},
		},
		Fail: pipeline.GateCondition{
			Path:   "status",
			Values: []string{"failed", "error"},
		},
		Required: true,
	}

	gateResult := s.evaluateGate(clawID, "validate", gate)
	if gateResult.Verdict != "fail" {
		t.Fatalf("verdict = %q, want fail (nonzero exit with valid JSON should still evaluate gate)", gateResult.Verdict)
	}
	if gateResult.MatchedPath != "status" {
		t.Fatalf("matched_path = %q, want status", gateResult.MatchedPath)
	}
	if gateResult.MatchedValue != "failed" {
		t.Fatalf("matched_value = %q, want failed", gateResult.MatchedValue)
	}

	// Verify the gate result was persisted
	var verdict string
	if err := db.QueryRow(`SELECT verdict FROM pipeline_gate_results WHERE claw_id=? AND stage_id=?`, clawID, "validate").Scan(&verdict); err != nil {
		t.Fatalf("select gate result: %v", err)
	}
	if verdict != "fail" {
		t.Fatalf("db verdict = %q, want fail", verdict)
	}
}

func TestGateErrorOnNonzeroExitNoValidJSON(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-gate-nonzero-nojson"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "",
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Simulate a run that exited nonzero with no valid JSON output
	result := &pipelineRunResult{
		ExitCode: 1,
		Stdout:   "Error: could not connect to CodeBuild",
		Stderr:   "exit status 1",
	}
	s.persistPipelineOutput(clawID, "validate", "android_validation", result)

	gate := &pipeline.Gate{
		Output: "android_validation",
		Pass: pipeline.GateCondition{
			Path:   "status",
			Values: []string{"passed"},
		},
		Fail: pipeline.GateCondition{
			Path:   "status",
			Values: []string{"failed"},
		},
		Required: true,
	}

	gateResult := s.evaluateGate(clawID, "validate", gate)
	if gateResult.Verdict != "error" {
		t.Fatalf("verdict = %q, want error (nonzero exit with no valid JSON should produce error verdict)", gateResult.Verdict)
	}
}

func TestGateSkippedAsPassAutoTransition(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawID = "claw-gate-skipped-pass"
	_, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, tags, created_at) VALUES(?,?,?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "test-claw", "base", "connected", "", `["factory:skipped-factory"]`,
	)
	if err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// No output stored — output is missing, but treat_skipped_as_pass is true
	gate := &pipeline.Gate{
		Output:             "missing_output",
		TreatSkippedAsPass: true,
	}

	result := s.evaluateGate(clawID, "validate", gate)
	if result.Verdict != "skipped" {
		t.Fatalf("verdict = %q, want skipped", result.Verdict)
	}

	// Create a pipeline with a gate_result: pass trigger that should match
	factory := &types.FactoryConfig{
		Name:     "skipped-factory",
		Template: "base",
		PipelineYAML: `
stages:
  - id: validate
    label: "Validate"
    entry: true
    on_enter:
      inject: "Start validating"
    gate:
      output: missing_output
      treat_skipped_as_pass: true
  - id: create_pr
    label: "Create PR"
    triggers:
      - gate_result:
          stage: validate
          verdict: pass
    on_enter:
      inject: "Skipped treated as pass, create PR"
`,
	}
	s.hubCfg.Factories = []*types.FactoryConfig{factory}

	// Set claw to validate stage
	_, err = db.Exec(`UPDATE claws SET pipeline_stage='validate' WHERE id=?`, clawID)
	if err != nil {
		t.Fatalf("update stage: %v", err)
	}

	// Simulate the auto-transition that would happen after gate evaluation
	// The skipped verdict should be normalised to pass for auto-transition
	ctx := pipelineContext{Factory: factory, IssueID: ""}
	s.autoTransitionAfterGate(clawID, "validate", "pass", ctx)

	// Verify the stage transitioned to create_pr
	var stage string
	if err := db.QueryRow(`SELECT pipeline_stage FROM claws WHERE id=?`, clawID).Scan(&stage); err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if stage != "create_pr" {
		t.Fatalf("stage = %q, want create_pr (skipped should be normalised to pass for auto-transition)", stage)
	}
}

func TestRoutedGateResultDoesNotStartItsOwnAgentTurn(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")
	const clawID = "claw-routed-gate-notice"
	if _, err := db.Exec(`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`, clawID, "test-tenant-id", "AMB-12", "base", "connected", "depot_ci"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO pipeline_outputs(claw_id, stage_id, output_name, exit_code, stdout, stderr, parsed_json, created_at) VALUES(?,?,?,?,?,?,?,datetime('now'))`, clawID, "depot_ci", "depot_ci", 0, `{"status":"passed"}`, "", `{"status":"passed"}`); err != nil {
		t.Fatal(err)
	}
	factory := &types.FactoryConfig{Name: "linear-todo", PipelineYAML: `
stages:
  - id: depot_ci
    label: Monitor Depot CI
    gate:
      output: depot_ci
      pass:
        path: status
        values: [passed]
  - id: ci_passed
    label: Review Pull Requests
    triggers:
      - gate_result:
          stage: depot_ci
          verdict: pass
    on_enter:
      inject: Inspect every review thread.
`}
	stage := pipeline.Stage{
		ID:    "depot_ci",
		Label: "Monitor Depot CI",
		Gate: &pipeline.Gate{
			Output: "depot_ci",
			Pass:   pipeline.GateCondition{Path: "status", Values: []string{"passed"}},
		},
	}
	if _, err := s.runOnEnter(clawID, stage, pipelineContext{Factory: factory}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(testWaitTimeout)
	for s.getPipelineStage(clawID) != "ci_passed" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := s.getPipelineStage(clawID); got != "ci_passed" {
		t.Fatalf("pipeline stage = %q, want ci_passed", got)
	}
	var gateDelivered, stageDelivered interface{}
	if err := db.QueryRow(`SELECT delivered_at FROM messages WHERE claw_id=? AND content='[hub] ✓ Gate passed: Monitor Depot CI'`, clawID).Scan(&gateDelivered); err != nil {
		t.Fatal(err)
	}
	if gateDelivered == nil {
		t.Fatal("routed gate bookkeeping was left pending for agent delivery")
	}
	// The stage flips before on_enter queues its prompt, so wait for the row.
	stagePrompt := func() error {
		return db.QueryRow(`SELECT delivered_at FROM messages WHERE claw_id=? AND content='Inspect every review thread.'`, clawID).Scan(&stageDelivered)
	}
	err := stagePrompt()
	for errors.Is(err, sql.ErrNoRows) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		err = stagePrompt()
	}
	if err != nil {
		t.Fatal(err)
	}
	if stageDelivered != nil {
		t.Fatal("destination stage prompt should remain pending until the claw is connected")
	}
}

func TestBuildWorkspaceRunCommand(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	const clawNoFlake = "claw-no-flake"
	_, err := db.Exec(`INSERT INTO claws(id, tenant_id, name, template, status, template_files, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`, clawNoFlake, "test-tenant-id", "no-flake", "base", "connected", "{}")
	if err != nil {
		t.Fatalf("insert no-flake: %v", err)
	}
	got, err := s.buildWorkspaceRunCommand(clawNoFlake, "depot --version")
	if err != nil {
		t.Fatalf("no-flake: %v", err)
	}
	if !strings.Contains(got, `cd "$HOME/.openclaw/workspace" && depot --version`) || strings.Contains(got, "flake-run") {
		t.Fatalf("no-flake command = %q, want plain cd form", got)
	}

	const clawWithFlake = "claw-with-flake"
	filesWithFlake := `{"flake.nix": "{ }", "flake.lock": "{}" }`
	_, err = db.Exec(`INSERT INTO claws(id, tenant_id, name, template, status, template_files, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`, clawWithFlake, "test-tenant-id", "with-flake", "base", "connected", filesWithFlake)
	if err != nil {
		t.Fatalf("insert with-flake: %v", err)
	}
	got, err = s.buildWorkspaceRunCommand(clawWithFlake, "depot ci --foo bar")
	if err != nil {
		t.Fatalf("with-flake: %v", err)
	}
	if !strings.Contains(got, "flake-run") || !strings.Contains(got, "depot ci --foo bar") {
		t.Fatalf("with-flake command = %q, want flake-run wrapper", got)
	}
	if !strings.Contains(got, `cd "$HOME/.openclaw/workspace"`) {
		t.Fatalf("with-flake command must preserve workspace cd: %q", got)
	}

	// Fail-closed on bad metadata (per Greptile P1 for #526).
	// Unknown claw should error (no silent "no flake" fallback).
	_, err = s.buildWorkspaceRunCommand("nonexistent-claw", "echo hi")
	if err == nil {
		t.Fatal("expected error for unknown claw")
	}

	// Bad JSON in template_files should error (not default to plain command).
	const clawBadJSON = "claw-bad-json"
	_, err = db.Exec(`INSERT INTO claws(id, tenant_id, name, template, status, template_files, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`, clawBadJSON, "test-tenant-id", "bad-json", "base", "connected", "not-valid-json{]")
	if err != nil {
		t.Fatalf("insert bad-json: %v", err)
	}
	_, err = s.buildWorkspaceRunCommand(clawBadJSON, "echo hi")
	if err == nil {
		t.Fatal("expected error for bad template_files JSON")
	}
}

// commentIssueMock is a lightweight tracker mock that captures the last
// comment body received per integration path. Each integration's rendered
// text is stored on lastBody keyed by integration name so tests can assert
// on the actual bytes the pipeline sent.
type commentIssueMock struct {
	*httptest.Server
	mu          sync.Mutex
	lastBody    map[string]string
	callCount   map[string]int
	forceStatus int
	// order captures each request kind in receive order for coexistence checks.
	order []string
}

func newCommentIssueMock(t *testing.T, forceStatus int) *commentIssueMock {
	t.Helper()
	m := &commentIssueMock{
		lastBody:    map[string]string{},
		callCount:   map[string]int{},
		forceStatus: forceStatus,
	}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		defer m.mu.Unlock()
		switch {
		case r.URL.Path == "/graphql":
			// Linear: first call is issue lookup, second is commentCreate mutation.
			var q struct {
				Query     string            `json:"query"`
				Variables map[string]string `json:"variables"`
			}
			_ = json.Unmarshal(bodyBytes, &q)
			if strings.Contains(q.Query, "commentCreate") {
				m.callCount["linear"]++
				m.order = append(m.order, "linear-comment")
				m.lastBody["linear"] = q.Variables["body"]
				if m.forceStatus != 0 {
					w.WriteHeader(m.forceStatus)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"commentCreate": map[string]any{"success": true}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"issue": map[string]any{"id": "issue-uuid"}},
			})
		case strings.HasSuffix(r.URL.Path, "/comment") && strings.Contains(r.URL.Path, "/rest/api/2/issue/"):
			m.callCount["jira"]++
			m.order = append(m.order, "jira-comment")
			var payload struct {
				Body string `json:"body"`
			}
			_ = json.Unmarshal(bodyBytes, &payload)
			m.lastBody["jira"] = payload.Body
			if m.forceStatus != 0 {
				w.WriteHeader(m.forceStatus)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case strings.HasSuffix(r.URL.Path, "/transitions") && r.Method == http.MethodGet:
			// Jira move_issue lookup — return a matching transition ID.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"transitions": []map[string]any{{"id": "1", "name": "In Progress", "to": map[string]string{"name": "In Progress"}}},
			})
		case strings.HasSuffix(r.URL.Path, "/transitions"):
			m.callCount["jira-move"]++
			m.order = append(m.order, "jira-move")
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/comments") && strings.Contains(r.URL.Path, "/repos/"):
			m.callCount["github"]++
			m.order = append(m.order, "github-comment")
			var payload struct {
				Body string `json:"body"`
			}
			_ = json.Unmarshal(bodyBytes, &payload)
			m.lastBody["github"] = payload.Body
			if m.forceStatus != 0 {
				w.WriteHeader(m.forceStatus)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case strings.Contains(r.URL.Path, "/api/v3/stories/") && strings.HasSuffix(r.URL.Path, "/comments"):
			m.callCount["shortcut"]++
			m.order = append(m.order, "shortcut-comment")
			var payload struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(bodyBytes, &payload)
			m.lastBody["shortcut"] = payload.Text
			// Record the story ID from the path so tests can verify sc- prefix stripping.
			m.lastBody["shortcut-path"] = r.URL.Path
			if m.forceStatus != 0 {
				w.WriteHeader(m.forceStatus)
				return
			}
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(m.Close)
	return m
}

const commentIssueTestPRURL = "https://github.com/acme/repo/pull/42"

// clawHubMessages returns the persisted hub-role message bodies for a claw.
// Comment_issue tests use this to assert start notices and warnings.
func clawHubMessages(t *testing.T, db *sql.DB, clawID string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT content FROM messages WHERE claw_id=? AND role='hub' ORDER BY created_at ASC, rowid ASC`, clawID)
	if err != nil {
		t.Fatalf("select messages: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			t.Fatalf("scan message: %v", err)
		}
		out = append(out, content)
	}
	return out
}

func clawHasHubMessage(t *testing.T, db *sql.DB, clawID, needle string) bool {
	t.Helper()
	for _, msg := range clawHubMessages(t, db, clawID) {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func TestRunOnEnterCommentIssueJiraRendersBodyWithPR(t *testing.T) {
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	mock := newCommentIssueMock(t, 0)
	s, db := NewTestServerWithConfig(t, &types.HubConfig{}, "", "", "")
	s.jiraBaseURL = mock.URL
	s.trackerMoveBackoff = func(int) time.Duration { return 0 }

	workspace := &types.WorkspaceConfig{Name: "workspace"}
	workflow := &types.WorkflowConfig{Name: "wf", Integration: "jira", Workspace: "default"}
	SaveWorkspaceForTest(t, workspace, []*types.WorkflowConfig{workflow})
	SaveWorkspaceIssueTrackerWithBaseForTest(t, "workspace", "jira", "default", mock.URL, "user", "token", "")

	const clawID = "claw-comment-jira"
	if _, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "claw", "base", "connected",
	); err != nil {
		t.Fatalf("insert claw: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO claw_prs(id, claw_id, repo, pr_number, pr_url, created_at) VALUES(?,?,?,?,?,datetime('now'))`,
		"pr-1", clawID, "acme/repo", 42, commentIssueTestPRURL,
	); err != nil {
		t.Fatalf("insert claw_prs: %v", err)
	}

	stage := pipeline.Stage{
		ID: "notify",
		OnEnter: pipeline.OnEnter{
			CommentIssue: pipeline.CommentIssueAction{
				Body: "Ticket: {{.Issue.Identifier}} PR: {{.PullRequest.URL}}",
			},
		},
	}

	if _, err := s.runOnEnter(clawID, stage, pipelineContext{Workspace: workspace, Workflow: workflow, IssueID: "PROJ-1"}); err != nil {
		t.Fatalf("runOnEnter: %v", err)
	}
	if got := mock.lastBody["jira"]; got != "Ticket: PROJ-1 PR: "+commentIssueTestPRURL {
		t.Fatalf("jira body = %q, want rendered template with issue+PR", got)
	}
	if mock.callCount["jira"] != 1 {
		t.Fatalf("jira comment call count = %d, want 1", mock.callCount["jira"])
	}
	// Start notice should reach the transcript before the dispatch.
	if !clawHasHubMessage(t, db, clawID, `▶ Posting comment_issue for stage "notify"`) {
		t.Fatal("expected start notice in transcript")
	}
}

func TestRunOnEnterCommentIssueLinearUsesLinearBranch(t *testing.T) {
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	mock := newCommentIssueMock(t, 0)
	s, db := NewTestServerWithConfig(t, &types.HubConfig{}, "", mock.URL, "")
	s.trackerMoveBackoff = func(int) time.Duration { return 0 }

	workspace := &types.WorkspaceConfig{Name: "workspace"}
	workflow := &types.WorkflowConfig{Name: "wf", Integration: "linear", Workspace: "default"}
	SaveWorkspaceForTest(t, workspace, []*types.WorkflowConfig{workflow})
	SaveWorkspaceIssueTrackerForTest(t, "workspace", "linear", "default", "linear-token", "")

	const clawID = "claw-comment-linear"
	if _, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "claw", "base", "connected",
	); err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID: "notify",
		OnEnter: pipeline.OnEnter{
			CommentIssue: pipeline.CommentIssueAction{Body: "Ticket: {{.Issue.Identifier}}"},
		},
	}

	if _, err := s.runOnEnter(clawID, stage, pipelineContext{Workspace: workspace, Workflow: workflow, IssueID: "ELA-1"}); err != nil {
		t.Fatalf("runOnEnter: %v", err)
	}
	if got := mock.lastBody["linear"]; got != "Ticket: ELA-1" {
		t.Fatalf("linear body = %q, want rendered template", got)
	}
	if mock.callCount["linear"] != 1 {
		t.Fatalf("linear comment call count = %d, want 1", mock.callCount["linear"])
	}
}

func TestRunOnEnterCommentIssueGitHubIssues(t *testing.T) {
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	mock := newCommentIssueMock(t, 0)
	s, db := NewTestServerWithConfig(t, &types.HubConfig{}, mock.URL, "", "")
	s.trackerMoveBackoff = func(int) time.Duration { return 0 }

	workspace := &types.WorkspaceConfig{Name: "workspace"}
	workflow := &types.WorkflowConfig{Name: "wf", Integration: "github-issues", Workspace: "default"}
	SaveWorkspaceForTest(t, workspace, []*types.WorkflowConfig{workflow})
	SaveWorkspaceIssueTrackerForTest(t, "workspace", "github-issues", "default", "gh-token", "")

	const clawID = "claw-comment-gh"
	if _, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "claw", "base", "connected",
	); err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID: "notify",
		OnEnter: pipeline.OnEnter{
			CommentIssue: pipeline.CommentIssueAction{Body: "Hello from stage"},
		},
	}
	if _, err := s.runOnEnter(clawID, stage, pipelineContext{Workspace: workspace, Workflow: workflow, IssueID: "acme/repo/7"}); err != nil {
		t.Fatalf("runOnEnter: %v", err)
	}
	if got := mock.lastBody["github"]; got != "Hello from stage" {
		t.Fatalf("github body = %q, want %q", got, "Hello from stage")
	}
	if mock.callCount["github"] != 1 {
		t.Fatalf("github comment call count = %d, want 1", mock.callCount["github"])
	}
}

func TestRunOnEnterCommentIssueShortcutBareNumberGetsPrefix(t *testing.T) {
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	mock := newCommentIssueMock(t, 0)
	s, db := NewTestServerWithConfig(t, &types.HubConfig{}, "", "", mock.URL)
	s.trackerMoveBackoff = func(int) time.Duration { return 0 }

	workspace := &types.WorkspaceConfig{Name: "workspace"}
	workflow := &types.WorkflowConfig{Name: "wf", Integration: "shortcut", Workspace: "default"}
	SaveWorkspaceForTest(t, workspace, []*types.WorkflowConfig{workflow})
	SaveWorkspaceIssueTrackerForTest(t, "workspace", "shortcut", "default", "sc-token", "")

	const clawID = "claw-comment-sc"
	if _, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "claw", "base", "connected",
	); err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Bare numeric issue_id override — mirrors MoveIssue's sc- prefix rule.
	stage := pipeline.Stage{
		ID: "notify",
		OnEnter: pipeline.OnEnter{
			CommentIssue: pipeline.CommentIssueAction{Body: "hi", IssueID: "123"},
		},
	}
	if _, err := s.runOnEnter(clawID, stage, pipelineContext{Workspace: workspace, Workflow: workflow, IssueID: ""}); err != nil {
		t.Fatalf("runOnEnter: %v", err)
	}
	if mock.callCount["shortcut"] != 1 {
		t.Fatalf("shortcut comment call count = %d, want 1", mock.callCount["shortcut"])
	}
	if got := mock.lastBody["shortcut-path"]; got != "/api/v3/stories/123/comments" {
		t.Fatalf("shortcut path = %q, want /api/v3/stories/123/comments (sc- prefix stripping)", got)
	}
}

func TestRunOnEnterCommentIssueNonTerminalSwallowsError(t *testing.T) {
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	mock := newCommentIssueMock(t, http.StatusInternalServerError)
	s, db := NewTestServerWithConfig(t, &types.HubConfig{}, "", "", "")
	s.jiraBaseURL = mock.URL
	s.trackerMoveBackoff = func(int) time.Duration { return 0 }

	workspace := &types.WorkspaceConfig{Name: "workspace"}
	workflow := &types.WorkflowConfig{Name: "wf", Integration: "jira", Workspace: "default"}
	SaveWorkspaceForTest(t, workspace, []*types.WorkflowConfig{workflow})
	SaveWorkspaceIssueTrackerWithBaseForTest(t, "workspace", "jira", "default", mock.URL, "u", "t", "")

	const clawID = "claw-comment-nonterm-swallow"
	if _, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "claw", "base", "connected",
	); err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Non-terminal stage with a failing comment must not return an error —
	// tracker comment failures are logged + injected as warnings only,
	// matching move_issue/add_labels/close_issue.
	stage := pipeline.Stage{
		ID: "notify",
		OnEnter: pipeline.OnEnter{
			CommentIssue: pipeline.CommentIssueAction{Body: "hi"},
		},
	}
	if _, err := s.runOnEnter(clawID, stage, pipelineContext{Workspace: workspace, Workflow: workflow, IssueID: "PROJ-1"}); err != nil {
		t.Fatalf("runOnEnter returned error on non-terminal stage with failing comment: %v", err)
	}
	if !clawHasHubMessage(t, db, clawID, "comment_issue failed") {
		t.Fatal("expected warning message injected on failure")
	}
}

func TestRunOnEnterCommentIssueTerminalStageSwallowsError(t *testing.T) {
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	mock := newCommentIssueMock(t, http.StatusInternalServerError)
	s, db := NewTestServerWithConfig(t, &types.HubConfig{}, "", "", "")
	s.jiraBaseURL = mock.URL
	s.trackerMoveBackoff = func(int) time.Duration { return 0 }

	workspace := &types.WorkspaceConfig{Name: "workspace"}
	workflow := &types.WorkflowConfig{Name: "wf", Integration: "jira", Workspace: "default"}
	SaveWorkspaceForTest(t, workspace, []*types.WorkflowConfig{workflow})
	SaveWorkspaceIssueTrackerWithBaseForTest(t, "workspace", "jira", "default", mock.URL, "u", "t", "")

	const clawID = "claw-comment-terminal"
	if _, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "claw", "base", "connected",
	); err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Terminal stage must never return an error just because the comment
	// dispatch failed — the workflow's termination path must still run.
	stage := pipeline.Stage{
		ID:       "final",
		Terminal: true,
		OnEnter: pipeline.OnEnter{
			CommentIssue: pipeline.CommentIssueAction{Body: "hi"},
		},
	}
	if _, err := s.runOnEnter(clawID, stage, pipelineContext{Workspace: workspace, Workflow: workflow, IssueID: "PROJ-1"}); err != nil {
		t.Fatalf("runOnEnter on terminal stage returned error: %v", err)
	}
}

func TestRunOnEnterMoveAndCommentIssueBothFire(t *testing.T) {
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	mock := newCommentIssueMock(t, 0)
	s, db := NewTestServerWithConfig(t, &types.HubConfig{}, "", "", "")
	s.jiraBaseURL = mock.URL
	s.trackerMoveBackoff = func(int) time.Duration { return 0 }

	workspace := &types.WorkspaceConfig{Name: "workspace"}
	workflow := &types.WorkflowConfig{Name: "wf", Integration: "jira", Workspace: "default"}
	SaveWorkspaceForTest(t, workspace, []*types.WorkflowConfig{workflow})
	SaveWorkspaceIssueTrackerWithBaseForTest(t, "workspace", "jira", "default", mock.URL, "u", "t", "")

	const clawID = "claw-both"
	if _, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "claw", "base", "connected",
	); err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	stage := pipeline.Stage{
		ID: "notify",
		OnEnter: pipeline.OnEnter{
			MoveIssue:    pipeline.MoveIssueAction{Status: "In Progress"},
			CommentIssue: pipeline.CommentIssueAction{Body: "moved and commented"},
		},
	}
	if _, err := s.runOnEnter(clawID, stage, pipelineContext{Workspace: workspace, Workflow: workflow, IssueID: "PROJ-1"}); err != nil {
		t.Fatalf("runOnEnter: %v", err)
	}
	if mock.callCount["jira-move"] != 1 {
		t.Fatalf("jira move call count = %d, want 1", mock.callCount["jira-move"])
	}
	if mock.callCount["jira"] != 1 {
		t.Fatalf("jira comment call count = %d, want 1", mock.callCount["jira"])
	}
	// Move must dispatch before comment so the comment observes post-move state.
	var moveIdx, commentIdx = -1, -1
	for i, kind := range mock.order {
		if kind == "jira-move" && moveIdx == -1 {
			moveIdx = i
		}
		if kind == "jira-comment" && commentIdx == -1 {
			commentIdx = i
		}
	}
	if moveIdx == -1 || commentIdx == -1 || moveIdx > commentIdx {
		t.Fatalf("expected move to precede comment, order = %v", mock.order)
	}
}

func TestRunOnEnterCommentIssueEmptyBodyIsNoOp(t *testing.T) {
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	mock := newCommentIssueMock(t, 0)
	s, db := NewTestServerWithConfig(t, &types.HubConfig{}, "", "", "")
	s.jiraBaseURL = mock.URL
	s.trackerMoveBackoff = func(int) time.Duration { return 0 }

	workspace := &types.WorkspaceConfig{Name: "workspace"}
	workflow := &types.WorkflowConfig{Name: "wf", Integration: "jira", Workspace: "default"}
	SaveWorkspaceForTest(t, workspace, []*types.WorkflowConfig{workflow})
	SaveWorkspaceIssueTrackerWithBaseForTest(t, "workspace", "jira", "default", mock.URL, "u", "t", "")

	const clawID = "claw-comment-empty"
	if _, err := db.Exec(
		`INSERT INTO claws(id, tenant_id, name, template, status, created_at) VALUES(?,?,?,?,?,datetime('now'))`,
		clawID, "test-tenant-id", "claw", "base", "connected",
	); err != nil {
		t.Fatalf("insert claw: %v", err)
	}

	// Empty Body must short-circuit before the start notice and dispatch.
	stage := pipeline.Stage{
		ID: "notify",
		OnEnter: pipeline.OnEnter{
			CommentIssue: pipeline.CommentIssueAction{Body: ""},
		},
	}
	if _, err := s.runOnEnter(clawID, stage, pipelineContext{Workspace: workspace, Workflow: workflow, IssueID: "PROJ-1"}); err != nil {
		t.Fatalf("runOnEnter: %v", err)
	}
	if mock.callCount["jira"] != 0 {
		t.Fatalf("expected 0 jira comment calls for empty body, got %d", mock.callCount["jira"])
	}
	if clawHasHubMessage(t, db, clawID, "Posting comment_issue") {
		t.Fatal("empty body must not emit start notice")
	}
}

func TestRequiredGateRecoveryRouteSurvivesStageChange(t *testing.T) {
	s, db := NewTestServerWithConfig(t, &types.HubConfig{}, "", "", "")
	const clawID = "claw-required-recovery"
	if _, err := db.Exec(`INSERT INTO claws(id, tenant_id, name, template, status, pipeline_stage, created_at) VALUES(?,?,?,?,?,?,datetime('now'))`, clawID, "test-tenant-id", "test", "base", "connected", "implementation"); err != nil {
		t.Fatal(err)
	}
	s.persistPipelineOutput(clawID, "build_check", "build", &pipelineRunResult{Stdout: `{"status":"fail"}`})
	factory := &types.FactoryConfig{Name: "required-recovery", PipelineYAML: `
stages:
  - id: build_check
    entry: true
  - id: fix_build
    triggers:
      - gate_result: {stage: build_check, verdict: fail}
        from: build_check
`}
	// Move the stage before runOnEnter checks the required-gate route,
	// regardless of whether its asynchronous transition has run yet.
	if _, err := db.Exec(`CREATE TRIGGER move_before_required_gate_check AFTER INSERT ON messages
		WHEN NEW.content LIKE '[hub] Error: Required gate%'
		BEGIN UPDATE claws SET pipeline_stage='fix_build' WHERE id=NEW.claw_id; END`); err != nil {
		t.Fatal(err)
	}
	stage := pipeline.Stage{ID: "build_check", Gate: &pipeline.Gate{
		Output: "build", Required: true,
		Pass: pipeline.GateCondition{Path: "status", Values: []string{"pass"}},
		Fail: pipeline.GateCondition{Path: "status", Values: []string{"fail"}},
	}}
	if !s.transitionPipelineStageWithContext(clawID, stage, pipelineContext{Factory: factory}) {
		t.Fatal("expected stage transition")
	}
	var status, currentStage string
	if err := db.QueryRow(`SELECT status, pipeline_stage FROM claws WHERE id=?`, clawID).Scan(&status, &currentStage); err != nil {
		t.Fatal(err)
	}
	if status != "connected" || currentStage != "fix_build" {
		t.Fatalf("recovery claw: status=%q stage=%q", status, currentStage)
	}
	var stops int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=? AND content LIKE '%on_enter failed%'`, clawID).Scan(&stops); err != nil {
		t.Fatal(err)
	}
	if stops != 0 {
		t.Fatal("routed required gate stopped the claw")
	}
}

// ---- Stage B: per-stage session model on v1 stage entry (T-B3.13–T-B3.21) ----

const smPipelineYAML = `
stages:
  - id: start
    entry: true
  - id: research
    model: openai/gpt-5.5
    triggers:
      - message_contains: "[RESEARCH]"
    on_enter:
      inject: "research inject"
  - id: implement
    model: anthropic/claude-haiku-4-5
    on_enter:
      inject: "implement inject"
  - id: review
    on_enter:
      inject: "review inject"
  - id: done
    terminal: true
`

const smPipelineNoModelsYAML = `
stages:
  - id: start
    entry: true
  - id: research
    on_enter:
      inject: "research inject"
  - id: implement
    on_enter:
      inject: "implement inject"
  - id: review
    on_enter:
      inject: "review inject"
  - id: done
    terminal: true
`

func smV1Server(t *testing.T, pipelineYAML string) (*Server, *httptest.Server) {
	t.Helper()
	return smServer(t, &types.HubConfig{LLMKeys: smKeys(), Factories: []*types.FactoryConfig{{Name: "sm-factory", PipelineYAML: pipelineYAML}}})
}

func smV1Claw(t *testing.T, s *Server, id string, o smClawOpts) {
	t.Helper()
	o.Tags = `["factory:sm-factory"]`
	if o.Stage == "" {
		o.Stage = "start"
	}
	smInsertClaw(t, s, id, o)
}

func smTransition(t *testing.T, s *Server, id, stageID string) bool {
	t.Helper()
	ctx, ok := s.findPipelineContextForClaw(id)
	if !ok {
		t.Fatal("pipeline context not found")
	}
	stage := parsePipelineForContext(ctx).StageByID(stageID)
	if stage == nil {
		t.Fatalf("stage %q not found", stageID)
	}
	return s.transitionPipelineStageWithContext(id, *stage, ctx)
}

func smInjectRows(t *testing.T, s *Server, id, inject string) (rows, delivered int) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT COUNT(*), COUNT(delivered_at) FROM messages WHERE claw_id=? AND content LIKE ?`, id, "%"+inject+"%").Scan(&rows, &delivered); err != nil {
		t.Fatal(err)
	}
	return rows, delivered
}

func smInjectFrames(b *smBridge, inject string) int {
	n := 0
	for _, m := range b.messageFrames() {
		if strings.Contains(m.Content, inject) {
			n++
		}
	}
	return n
}

func smClawStatus(t *testing.T, s *Server, id string) string {
	t.Helper()
	var status string
	if err := s.db.QueryRow(`SELECT status FROM claws WHERE id=?`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// T-B3.13: the frame precedes the stage's inject and follows the stage notice.
func TestTransitionAppliesStageModelBeforeOnEnter(t *testing.T) {
	s, ts := smV1Server(t, smPipelineYAML)
	const id = "sm-v1-order"
	smV1Claw(t, s, id, smClawOpts{})
	b := smConnect(t, s, ts, id, true, smApply)
	noticeFirst := make(chan bool, 1)
	b.mu.Lock()
	b.observer = func(types.SessionModelPayload) {
		var notices int
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=? AND content='[hub] ▶ Stage: research'`, id).Scan(&notices)
		rows, _ := smInjectRows(t, s, id, "research inject")
		select {
		case noticeFirst <- notices == 1 && rows == 0:
		default:
		}
	}
	b.mu.Unlock()
	if !smTransition(t, s, id, "research") {
		t.Fatal("transition returned false")
	}
	seq := b.waitSequence(2)
	if seq[0] != "model:"+smOpenAIModel || !strings.Contains(seq[1], "research inject") {
		t.Fatalf("frames = %v, want session_model before the inject", seq)
	}
	if !<-noticeFirst {
		t.Fatal("session_model was not written after the stage notice and before on_enter")
	}
	if p := b.sessionModels()[0]; p.StageID != "research" {
		t.Fatalf("stage_id = %q", p.StageID)
	}
}

// T-B3.14: superseded (the hub's own stage re-read) skips on_enter.
func TestTransitionSupersededSkipsOnEnter(t *testing.T) {
	s, ts := smV1Server(t, smPipelineYAML)
	const id = "sm-v1-superseded"
	smV1Claw(t, s, id, smClawOpts{})
	b := smConnect(t, s, ts, id, true, smApply)
	unlock, ok := s.lockStageModel(context.Background(), id)
	if !ok {
		t.Fatal("lock")
	}
	done := make(chan bool, 1)
	go func() { done <- smTransition(t, s, id, "research") }()
	smEventually(t, func() bool { return len(hubNotices(t, s, id, "[hub] ▶ Stage: research")) == 1 }, "stage notice")
	if _, err := s.db.Exec(`UPDATE claws SET pipeline_stage='implement' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	unlock()
	if !<-done {
		t.Fatal("superseded transition reported not transitioned")
	}
	if rows, _ := smInjectRows(t, s, id, "research inject"); rows != 0 {
		t.Fatal("on_enter ran for a superseded stage")
	}
	if len(b.sessionModels()) != 0 {
		t.Fatal("frame sent for a superseded stage")
	}
	if evs := smEvents(t, s, id); len(evs) != 1 || evs[0].str("status") != "superseded" {
		t.Fatalf("events = %+v", evs)
	}
}

// T-B3.15: every outcome other than superseded runs on_enter once and never
// stops the agent.
func TestTransitionEveryOtherOutcomeRunsOnEnter(t *testing.T) {
	far := time.Now().Add(time.Hour).UnixNano()
	for _, tc := range []struct {
		name, stage, inject string
		opts                smClawOpts
		connect, capable    bool
		reply               smReply
		holdLock            bool
		status, reason      string
	}{
		{name: "applied", stage: "research", inject: "research inject", connect: true, capable: true, reply: smApply, status: "applied"},
		{name: "pending", stage: "research", inject: "research inject", connect: true, capable: true, reply: smStatus(types.SessionModelStatusPending), status: "pending"},
		{name: "unchanged", stage: "review", inject: "review inject", connect: true, reply: smApply, status: "unchanged"},
		{name: "deferred", stage: "research", inject: "research inject", status: "deferred"},
		{name: "unconfirmed", stage: "research", inject: "research inject", connect: true, capable: true, reply: smApply, holdLock: true, status: "unconfirmed", reason: "lock_timeout"},
		{name: "fallback not_seeded", stage: "implement", inject: "implement inject", connect: true, capable: true, reply: smApply,
			opts: smClawOpts{StageModels: `["` + smOpenAIModel + `"]`}, status: "fallback", reason: "not_seeded"},
		{name: "fallback provider_not_in_claw", stage: "research", inject: "research inject", connect: true, capable: true, reply: smApply,
			opts: smClawOpts{Providers: `["anthropic"]`}, status: "fallback", reason: "provider_not_in_claw"},
		{name: "fallback patch_rejected", stage: "research", inject: "research inject", connect: true, capable: true,
			reply: smSeq(smReject("refused"), smApply), status: "fallback", reason: "patch_rejected"},
		{name: "fallback stale_generation", stage: "research", inject: "research inject", connect: true, capable: true,
			reply: smSeq(smStale(far), smStale(far), smApply), status: "fallback", reason: "stale_generation"},
		{name: "fallback bridge_lacks_capability", stage: "research", inject: "research inject", connect: true, reply: smApply,
			status: "fallback", reason: "bridge_lacks_capability"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ts := smV1Server(t, smPipelineYAML)
			const id = "sm-v1-outcome"
			smV1Claw(t, s, id, tc.opts)
			var b *smBridge
			if tc.connect {
				b = smConnect(t, s, ts, id, tc.capable, tc.reply)
			}
			statusBefore := smClawStatus(t, s, id)
			if tc.holdLock {
				// The transition's switch context is 2*sessionModelWait; nothing
				// else reads the variable in this subtest (no frame is sent).
				prev := sessionModelWait
				sessionModelWait = 50 * time.Millisecond
				defer func() { sessionModelWait = prev }()
				unlock, ok := s.lockStageModel(context.Background(), id)
				if !ok {
					t.Fatal("lock")
				}
				defer unlock()
			}
			if !smTransition(t, s, id, tc.stage) {
				t.Fatal("transition returned false")
			}
			if got := s.getPipelineStage(id); got != tc.stage {
				t.Fatalf("stage = %q", got)
			}
			var stageEv *smEvent
			for _, ev := range smEvents(t, s, id) {
				if ev.str("origin") == "stage" {
					ev := ev
					stageEv = &ev
				}
			}
			if stageEv == nil || stageEv.str("status") != tc.status || stageEv.str("fallback_reason") != tc.reason {
				t.Fatalf("stage event = %+v, want %s/%s", stageEv, tc.status, tc.reason)
			}
			rows, delivered := smInjectRows(t, s, id, tc.inject)
			if rows != 1 {
				t.Fatalf("inject rows = %d, want 1", rows)
			}
			if tc.connect {
				smEventually(t, func() bool { return smInjectFrames(b, tc.inject) >= 1 }, "inject delivered")
				b.heartbeat()
				if n := smInjectFrames(b, tc.inject); n != 1 || delivered != 1 {
					t.Fatalf("inject frames = %d delivered rows = %d, want 1", n, delivered)
				}
			} else if delivered != 0 {
				t.Fatal("inject delivered without a connection")
			}
			if got := smClawStatus(t, s, id); got != statusBefore {
				t.Fatalf("claw status %q -> %q: agent stopped?", statusBefore, got)
			}
		})
	}
}

// T-B3.16: a stage without model resets to the default (P5), never inherits.
func TestTransitionStageWithoutModelResetsToDefault(t *testing.T) {
	for _, tc := range []struct {
		name, prev string
		capable    bool
		wantFrame  bool
		status     string
	}{
		{"previous model", smOpenAIModel, true, true, "applied"},
		{"never switched, capable", "", true, true, "applied"},
		{"default, capable", stageModelDefault, true, true, "applied"},
		{"never switched, old bridge", "", false, false, "unchanged"},
		{"default, old bridge", stageModelDefault, false, false, "unchanged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ts := smV1Server(t, smPipelineYAML)
			const id = "sm-v1-reset"
			smV1Claw(t, s, id, smClawOpts{Stage: "implement"})
			b := smConnect(t, s, ts, id, tc.capable, smApply)
			var gen int64
			if tc.prev != "" {
				gen = 55
			}
			smSetModelState(t, s, id, tc.prev, gen, tc.prev)
			if !smTransition(t, s, id, "review") {
				t.Fatal("transition returned false")
			}
			frames := b.sessionModels()
			if tc.wantFrame != (len(frames) == 1) || (tc.wantFrame && smWire(frames[0]) != "null") {
				t.Fatalf("frames = %+v", frames)
			}
			row := smRow(t, s, id)
			if tc.wantFrame && row.Desired != stageModelDefault {
				t.Fatalf("desired_model = %q, want default", row.Desired)
			}
			if !tc.wantFrame && (row.Desired != tc.prev || row.Gen != gen) {
				t.Fatalf("row = %+v", row)
			}
			if evs := smEvents(t, s, id); len(evs) != 1 || evs[0].str("status") != tc.status || evs[0].str("requested_model") != stageModelDefault {
				t.Fatalf("events = %+v", evs)
			}
		})
	}
}

func smAssertNoModelTraffic(t *testing.T, s *Server, b *smBridge, id string) {
	t.Helper()
	b.heartbeat()
	if frames := b.sessionModels(); len(frames) != 0 {
		t.Fatalf("session_model frames = %+v", frames)
	}
	if evs := smEvents(t, s, id); len(evs) != 0 {
		t.Fatalf("model events = %+v", evs)
	}
	if n := smNotices(t, s, id); len(n) != 0 {
		t.Fatalf("notices = %q", n)
	}
	if row := smRow(t, s, id); row.Desired != "" || row.Gen != 0 || row.Applied != "" || row.Fallback != "" {
		t.Fatalf("model columns written: %+v", row)
	}
}

// T-B3.17: a workflow without stage models, and a terminal stage, send nothing.
func TestTransitionWorkflowWithoutModelsSendsNothing(t *testing.T) {
	s, ts := smV1Server(t, smPipelineNoModelsYAML)
	const id = "sm-v1-nomodels"
	smV1Claw(t, s, id, smClawOpts{})
	b := smConnect(t, s, ts, id, true, smApply)
	for _, stage := range []string{"research", "implement", "review"} {
		if !smTransition(t, s, id, stage) {
			t.Fatalf("transition to %s returned false", stage)
		}
	}
	smAssertNoModelTraffic(t, s, b, id)
}

func TestTransitionTerminalStageSkipsSwitch(t *testing.T) {
	// Disconnected: a switch attempt would still write the intent and a
	// deferred event, so the row and the events prove the hook was skipped.
	// (A connected terminal stage tears the claw down, which is slow.)
	s, _ := smV1Server(t, smPipelineYAML)
	const id = "sm-v1-terminal"
	smV1Claw(t, s, id, smClawOpts{Stage: "review"})
	smTransition(t, s, id, "done")
	if got := s.getPipelineStage(id); got != "done" {
		t.Fatalf("stage = %q", got)
	}
	if evs := smEvents(t, s, id); len(evs) != 0 {
		t.Fatalf("model events = %+v", evs)
	}
	if row := smRow(t, s, id); row.Desired != "" || row.Gen != 0 {
		t.Fatalf("model columns written: %+v", row)
	}
}

// T-B3.18: a claw created before Stage B (stage_models NULL) never switches.
func TestTransitionClawWithNullStageModelsSendsNothing(t *testing.T) {
	s, ts := smV1Server(t, smPipelineYAML)
	const id = "sm-v1-nullmodels"
	smV1Claw(t, s, id, smClawOpts{StageModels: "NULL"})
	b := smConnect(t, s, ts, id, true, smApply)
	for _, stage := range []string{"research", "implement", "review"} {
		if !smTransition(t, s, id, stage) {
			t.Fatalf("transition to %s returned false", stage)
		}
	}
	smAssertNoModelTraffic(t, s, b, id)
}

func smInsertV2Attempt(t *testing.T, s *Server, clawID string) {
	t.Helper()
	ts := time.Now().UnixMilli()
	runID, attemptID := "run-"+clawID, "att-"+clawID
	if _, err := s.db.Exec(`INSERT INTO workflow_v2_runs(id,tenant_id,workspace_name,workflow_name,workspace_revision,workflow_revision,
		workspace_yaml,workflow_yaml,state,display_phase,state_version,status,current_attempt_id,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		runID, "test-tenant-id", "ws", "wf", "rev", "rev", "", "", "research", "research", 1, "active", attemptID, ts, ts); err != nil {
		t.Fatalf("insert v2 run: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO workflow_v2_attempts(id,run_id,claw_id,number,status,started_at) VALUES(?,?,?,?,?,?)`,
		attemptID, runID, clawID, 1, "active", ts); err != nil {
		t.Fatalf("insert v2 attempt: %v", err)
	}
}

// T-B3.19: v2 ownership by connection, by store, and fail closed.
func TestWorkflowV2OwnsClaw(t *testing.T) {
	s, _ := smServer(t, nil)
	smInsertClaw(t, s, "sm-v2-free", smClawOpts{NoTaskRun: true})
	smInsertClaw(t, s, "sm-v2-owned", smClawOpts{NoTaskRun: true})
	smInsertV2Attempt(t, s, "sm-v2-owned")
	smInsertClaw(t, s, "sm-v2-conn", smClawOpts{NoTaskRun: true})
	smInsertClaw(t, s, "sm-v2-conn-flag", smClawOpts{NoTaskRun: true})
	s.mu.Lock()
	s.claws["sm-v2-conn"] = &clawConn{id: "sm-v2-conn", tenantID: "test-tenant-id"}
	s.claws["sm-v2-conn-flag"] = &clawConn{id: "sm-v2-conn-flag", tenantID: "test-tenant-id", workflowV2Controlled: true}
	s.mu.Unlock()
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"sm-v2-free", false},
		{"sm-v2-owned", true},
		{"sm-v2-conn", false},
		{"sm-v2-conn-flag", true},
		{"sm-v2-missing-row", true},
	} {
		if got := s.workflowV2OwnsClaw(tc.id); got != tc.want {
			t.Errorf("workflowV2OwnsClaw(%s) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

func TestTransitionV2OwnedClawSkipsV1Hook(t *testing.T) {
	s, _ := smV1Server(t, smPipelineYAML)
	const id = "sm-v1-v2owned"
	smV1Claw(t, s, id, smClawOpts{})
	smInsertV2Attempt(t, s, id)
	smTransition(t, s, id, "research")
	if evs := smEvents(t, s, id); len(evs) != 0 {
		t.Fatalf("events = %+v", evs)
	}
	if row := smRow(t, s, id); row.Desired != "" || row.Gen != 0 {
		t.Fatalf("v1 hook wrote a v2-owned claw: %+v", row)
	}
}

// T-B3.20: a disconnected claw stores the intent; on register the switch
// precedes the queued inject.
func TestTransitionDeferredWhenDisconnected(t *testing.T) {
	s, ts := smV1Server(t, smPipelineYAML)
	const id = "sm-v1-deferred"
	smV1Claw(t, s, id, smClawOpts{})
	if !smTransition(t, s, id, "research") {
		t.Fatal("transition returned false")
	}
	row := smRow(t, s, id)
	if row.Desired != smOpenAIModel || row.Gen == 0 {
		t.Fatalf("row = %+v", row)
	}
	if rows, delivered := smInjectRows(t, s, id, "research inject"); rows != 1 || delivered != 0 {
		t.Fatalf("inject rows = %d delivered = %d", rows, delivered)
	}
	b := smConnect(t, s, ts, id, true, smApply)
	seq := b.waitSequence(2)
	if seq[0] != "model:"+smOpenAIModel || !strings.Contains(seq[1], "research inject") {
		t.Fatalf("frames = %v", seq)
	}
	if p := b.sessionModels()[0]; p.Generation != row.Gen {
		t.Fatalf("re-send generation = %d, want %d", p.Generation, row.Gen)
	}
}

// T-B3.21: a message-trigger transition waits for the ack off the read loop.
func TestMessageTriggerTransitionDoesNotBlockReadLoop(t *testing.T) {
	s, ts := smV1Server(t, smPipelineYAML)
	const id = "sm-v1-trigger"
	smV1Claw(t, s, id, smClawOpts{})
	b := smConnect(t, s, ts, id, true, smWithhold)
	b.send("message", types.HubMessage{Content: "[RESEARCH]"})
	held := b.waitSessionModels(1)[0]
	b.heartbeat()
	b.send("message", types.HubMessage{Content: "a second reply"})
	smEventually(t, func() bool {
		var n int
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=? AND role='claw' AND content='a second reply'`, id).Scan(&n)
		return n == 1
	}, "second reply persisted during the switch wait")
	if smInjectFrames(b, "research inject") != 0 {
		t.Fatal("inject delivered before the switch ack")
	}
	b.setReply(smApply)
	b.sendAck(*smApply(held))
	smEventually(t, func() bool { return smInjectFrames(b, "research inject") == 1 }, "inject after the ack")
	if row := smRow(t, s, id); row.Applied != smOpenAIModel {
		t.Fatalf("row = %+v", row)
	}
}
