package v2_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	v2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
)

const validWorkflowYAML = `
schema_version: 2
name: pull-request-delivery
enabled: true
initial_state: implementing

states:
  implementing:
    description: Work is in progress.
    phase: build
  awaiting_ci:
    description: A verified pull request exists and CI is unresolved.
    phase: pr
    invariant:
      pull_request:
        state: open
  fixing:
    description: Verified evidence indicates more work is required.
    phase: build
  awaiting_review:
    description: CI policy is satisfied.
    phase: review
  ready_to_merge:
    description: Ready.
    phase: review
  completed:
    phase: done
    terminal: true
  cancelled:
    phase: done
    terminal: true

transitions:
  pr_opened:
    from: implementing
    on: pull_request.verified_open
    when:
      pull_request:
        state: open
    to: awaiting_ci

  ci_satisfied:
    from: awaiting_ci
    on: ci.policy.evaluated
    when:
      ci:
        policy: merge_ready
        status: satisfied
    to: awaiting_review

  ci_failed:
    from: awaiting_ci
    on: ci.policy.evaluated
    when:
      ci:
        policy: merge_ready
        status: unsatisfied
    to: fixing

  fixes_pushed:
    from: fixing
    on: pull_request.head_changed
    to: awaiting_ci

  review_satisfied:
    from: awaiting_review
    on: review.policy.evaluated
    when:
      review:
        policy: required_review
        status: satisfied
    to: ready_to_merge

  review_unsatisfied:
    from: awaiting_review
    on: review.policy.evaluated
    when:
      review:
        policy: required_review
        status: unsatisfied
    to: fixing

  pull_request_merged:
    from: ready_to_merge
    on: pull_request.merged
    to: completed

commands:
  cancel:
    from: [implementing, awaiting_ci, fixing, awaiting_review, ready_to_merge]
    to: cancelled
    require_reason: true

ci:
  policies:
    merge_ready:
      all:
        - pipeline: github-pr
          checks: [lint, unit-tests]
        - pipeline: depot-container
          checks: [container-build]
      satisfied_for: current_pr_head

review:
  policies:
    required_review:
      all:
        - connection: github-reviews
          approvals:
            minimum: 1
      invalidate_on_new_head: true

delivery:
  pull_requests:
    required: true
    minimum: 1
    ci_policy: merge_ready
    review_policy: required_review
    completion: all_merged

events:
  ci.run.completed:
    clauses:
      - from: awaiting_ci
        when:
          all:
            - pipeline:
                equals: depot-container
            - conclusion:
                equals: failure
        assert:
          work.ci_failure_investigation_requested: true
        effects:
          - agent.task:
              prompt: Investigate the Depot CI failure.
`

func TestParseAndValidateWorkflowValidRFCShape(t *testing.T) {
	// Structural-only first (no workspace pair) — policies not pair-checked.
	// Use workflow without policy pipeline refs for pure validate... actually
	// ValidateWorkflow does not check pipeline refs; pair does.
	resolved, err := v2.ParseAndValidateWorkflow([]byte(validWorkflowYAML))
	if err != nil {
		t.Fatalf("ParseAndValidateWorkflow: %v", err)
	}
	if resolved.Workflow.Name != "pull-request-delivery" {
		t.Fatalf("name = %q", resolved.Workflow.Name)
	}
	if resolved.Revision == "" {
		t.Fatal("expected non-empty revision")
	}
	if resolved.Workflow.States["implementing"].Phase != v2.PhaseBuild {
		t.Fatalf("phase = %q, want build", resolved.Workflow.States["implementing"].Phase)
	}
	if resolved.Workflow.Delivery.PullRequests.Minimum != 1 {
		t.Fatalf("delivery minimum = %d, want 1", resolved.Workflow.Delivery.PullRequests.Minimum)
	}
}

func TestWorkflowRejectsUnknownDisplayPhase(t *testing.T) {
	yaml := `
schema_version: 2
name: invalid-phase
initial_state: s
states:
  s:
    phase: deploy
  done:
    terminal: true
`
	_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
	if err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("error = %v, want unsupported phase", err)
	}
}

func TestEnabledWorkflowRequiresDisplayPhaseForEveryState(t *testing.T) {
	yaml := `
schema_version: 2
name: missing-phase
enabled: true
initial_state: s
states:
  s:
    phase: build
  done:
    terminal: true
`
	_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
	if err == nil || !strings.Contains(err.Error(), "phase is required") {
		t.Fatalf("error = %v, want required phase", err)
	}
}

func TestWorkflowV2RejectsTranscriptControl(t *testing.T) {
	for name, yaml := range map[string]string{
		"event": `
schema_version: 2
name: transcript-event
initial_state: s
states:
  s: {}
  done: {terminal: true}
transitions:
  bad:
    from: s
    on: message.received
    to: done
`,
		"fact": `
schema_version: 2
name: transcript-fact
initial_state: s
states:
  s: {}
  done: {terminal: true}
transitions:
  bad:
    from: s
    on: custom.signal
    when:
      conversation:
        text:
          equals: "[DONE]"
    to: done
`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
			if err == nil || !strings.Contains(err.Error(), "conversation/transcript") {
				t.Fatalf("error = %v, want conversation/transcript rejection", err)
			}
		})
	}
}

func TestWorkflowV2RejectsTranscriptFactsInAgentTasks(t *testing.T) {
	workflow := `
schema_version: 2
name: transcript-agent-task
enabled: true
initial_state: build
states:
  build:
    phase: build
    on_enter:
      effects:
        - agent.task:
            prompt: Continue the work.
            include_facts: [conversation.body]
  done:
    phase: done
    terminal: true
`
	_, _, err := v2.ParseAndValidateWorkflowPair([]byte(workflow), []byte(validWorkspaceYAML))
	if err == nil || !strings.Contains(err.Error(), "conversation/transcript") {
		t.Fatalf("error = %v, want conversation/transcript rejection", err)
	}
}

func TestWorkflowV2AllowsMarkersAsInertDescription(t *testing.T) {
	yaml := `
schema_version: 2
name: inert-prose
initial_state: s
states:
  s:
    description: The agent may literally explain [DONE] here without changing state.
  done: {terminal: true}
`
	if _, err := v2.ParseAndValidateWorkflow([]byte(yaml)); err != nil {
		t.Fatalf("inert prose should remain valid: %v", err)
	}
}

func TestWorkflowDeliveryCannotDeclareRepositories(t *testing.T) {
	yaml := `
schema_version: 2
name: fixed-repositories
initial_state: s
states:
  s: {}
  done:
    terminal: true
delivery:
  pull_requests:
    required: true
    minimum: 1
    repositories: [primary]
`
	_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
	if err == nil || !strings.Contains(err.Error(), "field repositories not found") {
		t.Fatalf("error = %v, want strict unknown delivery repository field", err)
	}
}

func TestWorkflowRejectsUnknownDeliveryPolicy(t *testing.T) {
	yaml := `
schema_version: 2
name: bad-delivery-policy
initial_state: s
states:
  s: {}
  done:
    terminal: true
delivery:
  pull_requests:
    required: true
    minimum: 1
    ci_policy: missing
`
	_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
	if err == nil || !strings.Contains(err.Error(), "no ci policies") {
		t.Fatalf("error = %v, want no ci policies", err)
	}
}

func TestWorkflowRevisionStableAcrossCalls(t *testing.T) {
	a, err := v2.ParseAndValidateWorkflow([]byte(validWorkflowYAML))
	if err != nil {
		t.Fatal(err)
	}
	b, err := v2.ParseAndValidateWorkflow([]byte(validWorkflowYAML))
	if err != nil {
		t.Fatal(err)
	}
	if a.Revision == "" || a.Revision != b.Revision {
		t.Fatalf("revisions not stable: %q vs %q", a.Revision, b.Revision)
	}
}

func TestWorkflowPairValidWithWorkspace(t *testing.T) {
	rwf, rws, err := v2.ParseAndValidateWorkflowPair([]byte(validWorkflowYAML), []byte(validWorkspaceYAML))
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	if rwf.Revision == "" || rws.Revision == "" {
		t.Fatal("expected revisions for both")
	}
}

func TestWorkflowRejectsOverlappingEventClauses(t *testing.T) {
	yaml := `
schema_version: 2
name: overlap-clauses
initial_state: awaiting_ci
states:
  awaiting_ci: {}
  done:
    terminal: true
events:
  ci.run.completed:
    clauses:
      - from: awaiting_ci
        when:
          conclusion:
            equals: success
      - from: awaiting_ci
        when:
          conclusion:
            in: [success, failure]
`
	_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
	if err == nil {
		t.Fatal("expected overlap error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "overlapping clauses") {
		t.Fatalf("error missing overlapping clauses: %v", err)
	}
	if !strings.Contains(msg, "awaiting_ci") {
		t.Fatalf("error missing state path: %v", err)
	}
	if !strings.Contains(msg, "events.ci.run.completed.clauses") {
		t.Fatalf("error missing clause paths: %v", err)
	}
	if !strings.Contains(msg, "success") {
		t.Fatalf("error missing witness value: %v", err)
	}
}

func TestWorkflowRejectsOverlappingOutgoingTransitions(t *testing.T) {
	yaml := `
schema_version: 2
name: overlap-transitions
initial_state: awaiting_ci
states:
  awaiting_ci: {}
  good: {}
  bad: {}
  done:
    terminal: true
transitions:
  t1:
    from: awaiting_ci
    on: ci.policy.evaluated
    when:
      status:
        equals: satisfied
    to: good
  t2:
    from: awaiting_ci
    on: ci.policy.evaluated
    when:
      status:
        in: [satisfied, unsatisfied]
    to: bad
`
	_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
	if err == nil {
		t.Fatal("expected transition overlap error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "overlapping") {
		t.Fatalf("error = %v", err)
	}
	if !strings.Contains(msg, "transitions.t1") || !strings.Contains(msg, "transitions.t2") {
		t.Fatalf("error missing transition paths: %v", err)
	}
}

func TestWorkflowRejectsProtectedNamespaceWrite(t *testing.T) {
	yaml := `
schema_version: 2
name: protected-write
initial_state: s
states:
  s: {}
  done:
    terminal: true
events:
  custom.event:
    clauses:
      - from: s
        when:
          x:
            equals: 1
        assert:
          ci.conclusion: success
`
	_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
	if err == nil || !strings.Contains(err.Error(), "protected namespace") {
		t.Fatalf("error = %v, want protected namespace", err)
	}
	if !strings.Contains(err.Error(), "ci.conclusion") {
		t.Fatalf("error should name fact key: %v", err)
	}
}

func TestWorkflowRejectsUnknownPipelineRef(t *testing.T) {
	yaml := `
schema_version: 2
name: unknown-pipe
initial_state: s
states:
  s: {}
  done:
    terminal: true
ci:
  policies:
    merge_ready:
      all:
        - pipeline: does-not-exist
          checks: [lint]
`
	_, _, err := v2.ParseAndValidateWorkflowPair([]byte(yaml), []byte(validWorkspaceYAML))
	if err == nil || !strings.Contains(err.Error(), "unknown pipeline") {
		t.Fatalf("error = %v, want unknown pipeline", err)
	}
	if !strings.Contains(err.Error(), "does-not-exist") {
		t.Fatalf("error should name pipeline: %v", err)
	}
}

func TestWorkflowRejectsUnsupportedEvidencePolicyShape(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "operator", body: `ci:
  policies:
    bad:
      quorum:
        - pipeline: github-pr
          checks: [lint]`, want: "unsupported CI policy field"},
		{name: "empty checks", body: `ci:
  policies:
    bad:
      pipeline: github-pr
      checks: []`, want: "checks must be a non-empty list"},
		{name: "review minimum", body: `review:
  policies:
    bad:
      connection: github-reviews
      approvals:
        minimum: -1`, want: "non-negative integer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			yaml := `schema_version: 2
name: invalid-policy
initial_state: start
states:
  start:
    phase: plan
` + tt.body
			_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestWorkflowRejectsEffectWithoutCapability(t *testing.T) {
	// github-production has trigger_run restricted to false in validWorkspaceYAML
	yaml := `
schema_version: 2
name: no-cap
initial_state: s
states:
  s:
    on_enter:
      effects:
        - ci.trigger:
            pipeline: github-pr
            subject: current_pr_head
  done:
    terminal: true
`
	_, _, err := v2.ParseAndValidateWorkflowPair([]byte(yaml), []byte(validWorkspaceYAML))
	if err == nil {
		t.Fatal("expected capability error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "unsupported") && !strings.Contains(msg, "lacks capability") {
		t.Fatalf("error = %v, want unsupported/capability", err)
	}
	if !strings.Contains(msg, "github-pr") {
		t.Fatalf("error should name pipeline: %v", err)
	}
}

func TestWorkflowRejectsTerminalStateOnEnterEffects(t *testing.T) {
	yaml := `
schema_version: 2
name: terminal-effects
initial_state: s
states:
  s: {}
  done:
    terminal: true
    on_enter:
      effects:
        - agent.task:
            prompt: "done"
`
	_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
	if err == nil || !strings.Contains(err.Error(), "terminal states cannot have effects") {
		t.Fatalf("error = %v", err)
	}
}

func TestWorkflowRejectsTransitionToTerminalWithEffects(t *testing.T) {
	yaml := `
schema_version: 2
name: terminal-transition-effects
initial_state: s
states:
  s: {}
  done:
    terminal: true
transitions:
  bad:
    from: s
    to: done
    effects:
      - agent.task:
          prompt: "done"
`
	_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
	if err == nil || !strings.Contains(err.Error(), "transitions to terminal state") {
		t.Fatalf("error = %v", err)
	}
}

func TestWorkflowRejectsTerminalOutgoingTransition(t *testing.T) {
	yaml := `
schema_version: 2
name: terminal-out
initial_state: s
states:
  s: {}
  done:
    terminal: true
transitions:
  bad:
    from: done
    on: x
    to: s
`
	_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
	if err == nil || !strings.Contains(err.Error(), "terminal states cannot have outgoing") {
		t.Fatalf("error = %v", err)
	}
}

func TestWorkflowRejectsUnsupportedPredicate(t *testing.T) {
	for _, operator := range []string{"regex", "matches", "javascript", "shell", "gte"} {
		yaml := fmt.Sprintf(`
schema_version: 2
name: bad-pred
initial_state: s
states:
  s: {}
  done:
    terminal: true
events:
  e:
    clauses:
      - from: s
        when:
          conclusion:
            %s: failure
`, operator)
		_, err := v2.ParseAndValidateWorkflow([]byte(yaml))
		if err == nil || !strings.Contains(err.Error(), "unsupported predicate operator") {
			t.Fatalf("operator %q error = %v", operator, err)
		}
	}
}

func TestWorkflowDisjointClausesAccepted(t *testing.T) {
	yaml := `
schema_version: 2
name: disjoint
initial_state: awaiting_ci
states:
  awaiting_ci: {}
  done:
    terminal: true
events:
  ci.run.completed:
    clauses:
      - from: awaiting_ci
        when:
          conclusion:
            equals: success
      - from: awaiting_ci
        when:
          conclusion:
            equals: failure
`
	if _, err := v2.ParseAndValidateWorkflow([]byte(yaml)); err != nil {
		t.Fatalf("disjoint clauses should validate: %v", err)
	}
}

func TestWorkflowV2ExecRunEffectAccepted(t *testing.T) {
	wf := `
schema_version: 2
name: exec-run
enabled: true
initial_state: build
states:
  build:
    phase: build
    on_enter:
      effects:
        - exec.run:
            command: echo hello
            timeout: 1m
  done:
    phase: done
    terminal: true
`
	if _, _, err := v2.ParseAndValidateWorkflowPair([]byte(wf), []byte(validWorkspaceYAML)); err != nil {
		t.Fatalf("valid exec.run effect should validate: %v", err)
	}
}

func TestWorkflowV2DependencyUpdateEffectAccepted(t *testing.T) {
	wf := `
schema_version: 2
name: dependency-update
enabled: true
initial_state: build
states:
  build:
    phase: build
    on_enter:
      effects:
        - dependency.update:
            ecosystems: [go]
            timeout: 1m
  done:
    phase: done
    terminal: true
`
	if _, _, err := v2.ParseAndValidateWorkflowPair([]byte(wf), []byte(validWorkspaceYAML)); err != nil {
		t.Fatalf("valid dependency.update effect should validate: %v", err)
	}
}

func TestWorkflowV2ExecRunRejectsMissingCommand(t *testing.T) {
	wf := `
schema_version: 2
name: bad-exec
enabled: true
initial_state: build
states:
  build:
    phase: build
    on_enter:
      effects:
        - exec.run:
            timeout: 1m
  done:
    phase: done
    terminal: true
`
	_, _, err := v2.ParseAndValidateWorkflowPair([]byte(wf), []byte(validWorkspaceYAML))
	if err == nil || !strings.Contains(err.Error(), "command") {
		t.Fatalf("error = %v, want command missing", err)
	}
}

func TestWorkflowV2DependencyUpdateRejectsMissingEcosystems(t *testing.T) {
	wf := `
schema_version: 2
name: bad-dep
enabled: true
initial_state: build
states:
  build:
    phase: build
    on_enter:
      effects:
        - dependency.update:
            grouping: all
  done:
    phase: done
    terminal: true
`
	_, _, err := v2.ParseAndValidateWorkflowPair([]byte(wf), []byte(validWorkspaceYAML))
	if err == nil || !strings.Contains(err.Error(), "ecosystems") {
		t.Fatalf("error = %v, want ecosystems missing", err)
	}
}

func TestWorkflowV2CronTriggerValidation(t *testing.T) {
	base := `
schema_version: 2
name: cron-wf
enabled: true
initial_state: s
states:
  s:
    phase: build
  done:
    phase: done
    terminal: true
`
	tests := []struct {
		name    string
		trigger string
		wantErr string
	}{
		{
			name: "valid skip",
			trigger: `trigger:
  cron:
    schedule: "0 9 * * *"
    timezone: "America/New_York"
    overlap_policy: skip
    timeout: 30m`,
		},
		{
			name: "valid parallel without timezone",
			trigger: `trigger:
  cron:
    schedule: "0 9 * * *"
    overlap_policy: parallel`,
		},
		{
			name: "valid signal without timeout",
			trigger: `trigger:
  cron:
    schedule: "0 9 * * *"
    overlap_policy: signal
    timeout: "0"`,
		},
		{
			name: "missing schedule",
			trigger: `trigger:
  cron:
    overlap_policy: skip`,
			wantErr: "schedule is required",
		},
		{
			name: "invalid schedule",
			trigger: `trigger:
  cron:
    schedule: "not-a-cron"`,
			wantErr: "schedule",
		},
		{
			name: "invalid overlap policy",
			trigger: `trigger:
  cron:
    schedule: "0 9 * * *"
    overlap_policy: queue`,
			wantErr: "overlap_policy",
		},
		{
			name: "invalid timezone",
			trigger: `trigger:
  cron:
    schedule: "0 9 * * *"
    timezone: "Mars/Phobos"`,
			wantErr: "timezone",
		},
		{
			name: "invalid timeout",
			trigger: `trigger:
  cron:
    schedule: "0 9 * * *"
    timeout: "forever"`,
			wantErr: "timeout",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := v2.ParseAndValidateWorkflow([]byte(base + "\n" + tt.trigger))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestWorkflowV2ExecRunRejectsMissingCapability(t *testing.T) {
	ws := `
schema_version: 2
name: restricted
repositories:
  primary:
    provider: github
    repository: org/repo
execution:
  provider: daytona
  capability_restrictions:
    execute_command: false
`
	wf := `
schema_version: 2
name: restricted-wf
enabled: true
initial_state: build
states:
  build:
    phase: build
    on_enter:
      effects:
        - exec.run:
            command: echo hi
  done:
    phase: done
    terminal: true
`
	_, _, err := v2.ParseAndValidateWorkflowPair([]byte(wf), []byte(ws))
	if err == nil || !strings.Contains(err.Error(), "execute_command") {
		t.Fatalf("error = %v, want execute_command capability missing", err)
	}
}

func TestDeliveryBranchSelectors(t *testing.T) {
	workspace := "schema_version: 2\nname: test\nrepositories:\n  app:\n    provider: github\n    repository: org/app\n"
	for _, tc := range []struct {
		repository, pattern string
		valid               bool
	}{
		{"app", "deps/ts-minor-*", true}, {"app", "deps/[ab]?", true},
		{"", "deps/*", false}, {"org/app", "deps/*", false}, {"missing", "deps/*", false},
		{"app", "", false}, {"app", "[", false},
	} {
		t.Run(tc.repository+"/"+tc.pattern, func(t *testing.T) {
			workflow := fmt.Sprintf("schema_version: 2\nname: test\ninitial_state: ready\nstates:\n  ready: {}\ndelivery:\n  pull_requests:\n    branches:\n      - repository: %q\n        pattern: %q\n", tc.repository, tc.pattern)
			_, _, err := v2.ParseAndValidateWorkflowPair([]byte(workflow), []byte(workspace))
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t err=%v", tc.valid, err)
			}
		})
	}
	selector := &v2.PullRequestDelivery{Branches: []v2.PullRequestBranch{{Repository: "app", Pattern: "deps/ts-minor-*"}}}
	if !selector.MatchesBranch("app", "deps/ts-minor-123") || selector.MatchesBranch("other", "deps/ts-minor-123") || selector.MatchesBranch("app", "deps/ts-major-123") || selector.MatchesBranch("app", "deps/ts-minor-123/nested") {
		t.Fatal("unexpected glob matching")
	}
}

func TestParseWorkflowStateModel(t *testing.T) {
	wf, err := v2.ParseWorkflow([]byte(`
schema_version: 2
name: state-models
initial_state: zeta
states:
  zeta:
    model: openai/gpt-5.5
  alpha:
    model: ""
  mid: {}
  done:
    terminal: true
    model: anthropic/claude-sonnet-4-6
`))
	if err != nil {
		t.Fatalf("ParseWorkflow must accept states.<s>.model: %v", err)
	}
	if m := wf.States["zeta"].Model; m == nil || *m != "openai/gpt-5.5" {
		t.Fatalf("zeta Model = %v, want openai/gpt-5.5", m)
	}
	if m := wf.States["alpha"].Model; m == nil || *m != "" {
		t.Fatalf("alpha Model = %v, want present-empty", m)
	}
	if m := wf.States["mid"].Model; m != nil {
		t.Fatalf("mid Model = %q, want nil", *m)
	}

	refs := wf.StageModels()
	want := []types.StageModelRef{
		{StageID: "alpha", Model: "", Present: true},
		{StageID: "done", Model: "anthropic/claude-sonnet-4-6", Present: true, Terminal: true},
		{StageID: "mid"},
		{StageID: "zeta", Model: "openai/gpt-5.5", Present: true},
	}
	if len(refs) != len(want) {
		t.Fatalf("StageModels() = %+v, want %+v", refs, want)
	}
	for i := range want {
		if refs[i] != want[i] {
			t.Fatalf("StageModels()[%d] = %+v, want %+v", i, refs[i], want[i])
		}
	}

	var nilWF *v2.Workflow
	if refs := nilWF.StageModels(); refs != nil {
		t.Fatalf("nil workflow StageModels() = %+v, want nil", refs)
	}
}

func TestValidateWorkflowStateModels(t *testing.T) {
	cases := []struct {
		name     string
		model    string // YAML line value; empty means no model key
		terminal bool
		wantErr  string
	}{
		{name: "valid anthropic", model: `anthropic/claude-sonnet-4-6`},
		{name: "valid openai", model: `openai/gpt-5.5`},
		{name: "padded with spaces", model: `" openai/gpt-5.5 "`, wantErr: "must not have leading or trailing whitespace"},
		{name: "valid ollama", model: `"ollama/qwen2.5-coder:1.5b"`},
		{name: "absent"},
		{name: "terminal without model", terminal: true},
		{name: "present empty", model: `""`, wantErr: "model must not be empty"},
		{name: "malformed", model: `haiku`, wantErr: `must be "<provider>/<model>"`},
		{name: "malformed newline", model: `"openai/a\nb"`, wantErr: `"openai/a\nb"`},
		{name: "unknown provider", model: `groq/llama`, wantErr: `unknown provider "groq"`},
		{name: "codex", model: `codex/gpt-5.5`, wantErr: "codex/* is a CLI runtime"},
		{name: "terminal with valid model", model: `openai/gpt-5.5`, terminal: true, wantErr: "model is not allowed on terminal stages"},
		{name: "terminal with empty model", model: `""`, terminal: true, wantErr: "model is not allowed on terminal stages"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateID := "work"
			if tc.terminal {
				stateID = "done"
			}
			workModel, doneModel := "", ""
			if tc.model != "" {
				line := "\n    model: " + tc.model
				if tc.terminal {
					doneModel = line
				} else {
					workModel = line
				}
			}
			doc := fmt.Sprintf(`
schema_version: 2
name: state-model-wf
initial_state: work
states:
  work:
    description: Working.%s
  done:
    terminal: true%s
`, workModel, doneModel)
			wf, err := v2.ParseWorkflow([]byte(doc))
			if err != nil {
				t.Fatalf("ParseWorkflow: %v\n%s", err, doc)
			}
			// Runtime validation (pinned workflows of live runs) never rejects a model.
			if _, err := v2.ValidateWorkflow(wf); err != nil {
				t.Fatalf("ValidateWorkflow error = %v, want nil: models are checked on save only", err)
			}
			err = v2.ValidateStateModels(wf)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateStateModels error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateStateModels = nil, want error containing %q", tc.wantErr)
			}
			msg := err.Error()
			for _, want := range []string{tc.wantErr, `workflow "state-model-wf"`, "states." + stateID + ".model"} {
				if !strings.Contains(msg, want) {
					t.Fatalf("ValidateStateModels error = %q, want it to contain %q", msg, want)
				}
			}
			if strings.ContainsAny(msg, "\n\r") {
				t.Fatalf("ValidateStateModels error contains a raw line break: %q", msg)
			}
		})
	}
}

func TestValidateWorkflowAgainstWorkspaceRejectsStateModel(t *testing.T) {
	const anchor = "    description: Work is in progress.\n"
	if !strings.Contains(validWorkflowYAML, anchor) {
		t.Fatalf("fixture anchor %q missing from validWorkflowYAML", anchor)
	}
	withModel := func(model string) []byte {
		return []byte(strings.Replace(validWorkflowYAML, anchor, anchor+"    model: "+model+"\n", 1))
	}

	if _, _, err := v2.ParseAndValidateWorkflowPairForSave(withModel("openai/gpt-5.5"), []byte(validWorkspaceYAML)); err != nil {
		t.Fatalf("pair with valid state model: %v", err)
	}

	_, _, err := v2.ParseAndValidateWorkflowPairForSave(withModel("codex/x"), []byte(validWorkspaceYAML))
	if err == nil || !strings.Contains(err.Error(), "states.implementing.model") || !strings.Contains(err.Error(), "codex/* is a CLI runtime") {
		t.Fatalf("save pair validation error = %v, want codex rejection naming states.implementing.model", err)
	}
	// The runtime entry points (run start, pinned workflow load, delivery,
	// evidence, activation, timeout) accept the same document.
	if _, _, err := v2.ParseAndValidateWorkflowPair(withModel("codex/x"), []byte(validWorkspaceYAML)); err != nil {
		t.Fatalf("runtime pair validation rejected a state model: %v", err)
	}
}

// A pinned workflow whose model became invalid after the run started (a
// provider dropped from the allowlist, or a file pushed straight to the
// workspace repo) must still load for the live run; only saving rejects it.
func TestPinnedWorkflowWithInvalidStateModelStillLoads(t *testing.T) {
	const anchor = "    description: Work is in progress.\n"
	doc := []byte(strings.Replace(validWorkflowYAML, anchor, anchor+"    model: unknown/x\n", 1))
	if _, err := v2.ParseAndValidateWorkflow(doc); err != nil {
		t.Fatalf("runtime load rejected a pinned workflow with model unknown/x: %v", err)
	}
	if _, err := v2.ParseAndValidateWorkflowForSave(doc); err == nil || !strings.Contains(err.Error(), `unknown provider "unknown"`) {
		t.Fatalf("save validation = %v, want the unknown provider rejection", err)
	}
}

func TestParseWorkflowNullStateModelIsRejectedAsEmpty(t *testing.T) {
	doc := "schema_version: 2\nname: wf\ninitial_state: work\nstates:\n  work:\n    phase: build\n    model:\n  done:\n    phase: done\n    terminal: true\n"
	wf, err := v2.ParseWorkflow([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if wf.States["work"].Model == nil || *wf.States["work"].Model != "" {
		t.Fatalf("null model must be present and empty, got %v", wf.States["work"].Model)
	}
	if err := v2.ValidateStateModels(wf); err == nil || !strings.Contains(err.Error(), "model must not be empty") {
		t.Fatalf("ValidateStateModels() = %v, want model must not be empty", err)
	}
}
