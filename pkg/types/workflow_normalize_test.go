package types

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestWorkflowV1GitHubIssuesTriggerValidates(t *testing.T) {
	data := []byte(`
schema_version: v1
name: github-issue
trigger:
  github_issues:
    event: issue_labeled
    repositories:
      - elasticclaw/elasticclaw
    states:
      - open
    labels:
      - agent-ready
    labelers:
      - "*"
stages:
  - id: working
    entry: true
    on_enter:
      inject: start
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := workflow.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if workflow.Integration != "github-issues" {
		t.Fatalf("integration = %q, want github-issues", workflow.Integration)
	}
	if !strings.Contains(workflow.PipelineYAML, "stages:") {
		t.Fatalf("pipeline yaml did not contain stages: %q", workflow.PipelineYAML)
	}
}

func TestWorkflowV1GitHubIssuesTriggerExcludesRepositories(t *testing.T) {
	data := []byte(`
schema_version: v1
name: github-issue
trigger:
  github_issues:
    event: issue_labeled
    repositories:
      - someorg/*
    exclude_repositories:
      - someorg/skip-me
    states:
      - open
    labels:
      - agent-ready
stages:
  - id: working
    entry: true
    on_enter:
      inject: start
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := workflow.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if workflow.Trigger == nil || workflow.Trigger.GitHubIssues == nil {
		t.Fatalf("trigger.github_issues missing")
	}
	got := workflow.Trigger.GitHubIssues.ExcludeRepositories
	if len(got) != 1 || got[0] != "someorg/skip-me" {
		t.Fatalf("exclude_repositories = %#v, want [someorg/skip-me]", got)
	}
}

func TestWorkflowV1JiraProjectsValidateAsProjectKeys(t *testing.T) {
	data := []byte(`
schema_version: v1
name: jira-issue
trigger:
  jira:
    event: status_changed
    workspace: default
    projects:
      - KAN
    states:
      - Ready for Agent
stages:
  - id: working
    entry: true
    on_enter:
      inject: start
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if got := workflow.Integration; got != "jira" {
		t.Fatalf("integration = %q, want jira", got)
	}
	if got := workflow.TriggerRepos; len(got) != 1 || got[0] != "KAN" {
		t.Fatalf("trigger repos = %#v, want KAN project key", got)
	}
	if err := workflow.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func TestWorkflowV1GitHubIssuesTriggerRejectsInvalidExcludeRepositories(t *testing.T) {
	data := []byte(`
schema_version: v1
name: github-issue
trigger:
  github_issues:
    event: issue_labeled
    repositories:
      - someorg/*
    exclude_repositories:
      - not-a-valid-repo
    states:
      - open
    labels:
      - agent-ready
stages:
  - id: working
    entry: true
    on_enter:
      inject: start
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := workflow.Validate(); err == nil {
		t.Fatalf("expected validation error for invalid exclude_repositories, got nil")
	} else if !strings.Contains(err.Error(), "exclude_repositories[0]") {
		t.Fatalf("expected error to mention exclude_repositories[0], got %v", err)
	}
}

func TestWorkflowV1GitHubIssuesTriggerPreservesAgentStatusError(t *testing.T) {
	data := []byte(`
schema_version: v1
name: github-issue
trigger:
  github_issues:
    event: issue_labeled
    repositories:
      - elasticclaw/elasticclaw
    labels:
      - agent-ready
    agent_status_error: agent-error
stages:
  - id: working
    entry: true
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := workflow.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if got := workflow.Trigger.GitHubIssues.AgentStatusError; got != "agent-error" {
		t.Fatalf("agent_status_error = %q, want agent-error", got)
	}
}

func TestWorkflowNormalizePreservesStageIssueLabelSkips(t *testing.T) {
	data := []byte(`
schema_version: v1
name: github-issue
trigger:
  github_issues:
    event: issue_labeled
    repositories:
      - elasticclaw/elasticclaw
    labels:
      - agent-ready
stages:
  - id: review_loop
    skip_if:
      issue_labels:
        labels:
          - no review loop
      go_to: detect_android_changes
    skip_unless:
      issue_labels:
        labels:
          - with review loop
      go_to: detect_android_changes
    on_enter:
      inject: review
  - id: detect_android_changes
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if !strings.Contains(workflow.PipelineYAML, "skip_if:") {
		t.Fatalf("pipeline yaml did not preserve skip_if: %q", workflow.PipelineYAML)
	}
	if !strings.Contains(workflow.PipelineYAML, "skip_unless:") {
		t.Fatalf("pipeline yaml did not preserve skip_unless: %q", workflow.PipelineYAML)
	}
	if !strings.Contains(workflow.PipelineYAML, "no review loop") || !strings.Contains(workflow.PipelineYAML, "with review loop") {
		t.Fatalf("pipeline yaml did not preserve skip labels: %q", workflow.PipelineYAML)
	}
}

func TestWorkflowConfigRejectsInvalidRunKind(t *testing.T) {
	workflow := &WorkflowConfig{Name: "invalid-kind", RunKind: "typo"}
	err := workflow.Validate()
	if err == nil {
		t.Fatal("Validate() expected error")
	}
	if !strings.Contains(err.Error(), "invalid run_kind") {
		t.Fatalf("Validate() error = %v, want invalid run_kind", err)
	}
}

func TestWorkflowV1LinearTriggerValidates(t *testing.T) {
	data := []byte(`
schema_version: v1
name: linear-story
trigger:
  linear:
    event: status_changed
    team: ENG
    states:
      - Todo
    labels:
      - agent-ready
    assigned_to: marc
stages:
  - id: working
    entry: true
    on_enter:
      move_issue: In Progress
      inject: start
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := workflow.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if workflow.Integration != "linear" {
		t.Fatalf("integration = %q, want linear", workflow.Integration)
	}
	if workflow.Workspace != "" {
		t.Fatalf("workspace = %q, want empty", workflow.Workspace)
	}
	if workflow.Team != "ENG" {
		t.Fatalf("team = %q, want ENG", workflow.Team)
	}
	if workflow.TriggerStatus != "Todo" {
		t.Fatalf("trigger status = %q, want Todo", workflow.TriggerStatus)
	}
	if workflow.AssignedTo != "marc" {
		t.Fatalf("assigned_to = %q, want marc", workflow.AssignedTo)
	}
	if !strings.Contains(workflow.PipelineYAML, "move_issue:") {
		t.Fatalf("pipeline yaml did not contain move_issue: %q", workflow.PipelineYAML)
	}
}

func TestWorkflowNormalizePreservesExcludeLabels(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{
			name: "linear",
			data: []byte(`
schema_version: v1
name: linear-story
trigger:
  linear:
    event: status_changed
    states: [Todo]
    exclude_labels: [Bug]
stages:
  - id: working
    entry: true
`),
		},
		{
			name: "shortcut",
			data: []byte(`
schema_version: v1
name: shortcut-story
trigger:
  shortcut:
    event: status_changed
    states: [Todo]
    exclude_labels: [Bug]
stages:
  - id: working
    entry: true
`),
		},
		{
			name: "github issues",
			data: []byte(`
schema_version: v1
name: github-issue
trigger:
  github_issues:
    event: issue_labeled
    repositories: [elasticclaw/elasticclaw]
    labels: [agent-ready]
    exclude_labels: [Bug]
stages:
  - id: working
    entry: true
`),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var workflow WorkflowConfig
			if err := yaml.Unmarshal(tt.data, &workflow); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if err := NormalizeWorkflowConfig(&workflow); err != nil {
				t.Fatalf("normalize: %v", err)
			}
			if got := strings.Join(workflow.ExcludeLabels, ","); got != "Bug" {
				t.Fatalf("ExcludeLabels = %q, want Bug", got)
			}
			if err := workflow.Validate(); err != nil {
				t.Fatalf("validate: %v", err)
			}
		})
	}
}

func TestWorkflowV1LinearTriggerPreservesAgentStatusError(t *testing.T) {
	data := []byte(`
schema_version: v1
name: linear-story
trigger:
  linear:
    event: status_changed
    states:
      - Todo
    agent_status_error: Agent Error
stages:
  - id: working
    entry: true
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := workflow.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if got := workflow.Trigger.Linear.AgentStatusError; got != "Agent Error" {
		t.Fatalf("agent_status_error = %q, want Agent Error", got)
	}
}

func TestWorkflowV1TriggersRejectBlankAgentStatusError(t *testing.T) {
	tests := []struct {
		name string
		wf   *WorkflowConfig
		want string
	}{
		{
			name: "github issues",
			wf: &WorkflowConfig{
				Name: "github-issue",
				Trigger: &WorkflowTrigger{GitHubIssues: &GitHubIssuesWorkflowTrigger{
					Event:            "issue_labeled",
					Repositories:     []string{"elasticclaw/elasticclaw"},
					AgentStatusError: "   ",
				}},
			},
			want: "trigger.github_issues.agent_status_error cannot be blank",
		},
		{
			name: "linear",
			wf: &WorkflowConfig{
				Name: "linear-story",
				Trigger: &WorkflowTrigger{Linear: &LinearWorkflowTrigger{
					Event:            "status_changed",
					States:           []string{"Todo"},
					AgentStatusError: "   ",
				}},
			},
			want: "trigger.linear.agent_status_error cannot be blank",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.wf.Validate()
			if err == nil {
				t.Fatal("Validate() expected error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestWorkflowNormalizePreservesStageGate(t *testing.T) {
	data := []byte(`
schema_version: v1
name: linear-story
trigger:
  linear:
    event: status_changed
    workspace: Fasterway
    states:
      - Todo
stages:
  - id: android_validation
    label: Android Validation
    triggers:
      - message_contains: "[DONE]"
    on_enter:
      run:
        command: python3 scripts/run_android_codebuild.py --source-dir next_mobile
        output: android_validation
    gate:
      output: android_validation
      pass:
        path: status
        values:
          - passed
          - skipped
      fail:
        path: status
        values:
          - failed
          - error
      required: true
      treat_skipped_as_pass: true
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	for _, want := range []string{
		"gate:",
		"output: android_validation",
		"path: status",
		"treat_skipped_as_pass: true",
	} {
		if !strings.Contains(workflow.PipelineYAML, want) {
			t.Fatalf("pipeline yaml did not contain %q: %s", want, workflow.PipelineYAML)
		}
	}
}

func TestWorkflowNormalizePreservesPlanGate(t *testing.T) {
	data := []byte(`
schema_version: v1
name: plan-gate-story
trigger:
  linear:
    event: status_changed
    workspace: amazecrm
    states:
      - Todo
stages:
  - id: plan
    entry: true
    on_enter:
      inject: write plan.json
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
      required: true
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(workflow.Stages) < 2 || !workflow.Stages[1].PlanGate {
		t.Fatalf("expected plan_gate parsed on authored stage, stages=%+v", workflow.Stages)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if !strings.Contains(workflow.PipelineYAML, "plan_gate: true") {
		t.Fatalf("pipeline yaml lost plan_gate after normalize:\n%s", workflow.PipelineYAML)
	}
	// Round-trip through pipeline parse would live in hub; ensure re-unmarshal keeps it.
	var again WorkflowConfig
	if err := yaml.Unmarshal([]byte(workflow.PipelineYAML), &again); err != nil {
		t.Fatalf("re-unmarshal pipeline yaml: %v", err)
	}
	// PipelineYAML is only stages wrapper — parse as stages blob
	var stagesOnly struct {
		Stages []WorkflowStage `yaml:"stages"`
	}
	if err := yaml.Unmarshal([]byte(workflow.PipelineYAML), &stagesOnly); err != nil {
		t.Fatalf("unmarshal stages: %v", err)
	}
	found := false
	for _, st := range stagesOnly.Stages {
		if st.ID == "plan_validate" && st.PlanGate {
			found = true
		}
	}
	if !found {
		t.Fatalf("plan_gate not preserved on plan_validate after normalize re-marshal: %+v", stagesOnly.Stages)
	}
}

func TestWorkflowV1ShortcutTriggerValidates(t *testing.T) {
	data := []byte(`
schema_version: v1
name: shortcut-story
trigger:
  shortcut:
    event: status_changed
    workspace: eng
    states:
      - Todo
    labels:
      - agent-ready
    assigned_to: marc
stages:
  - id: working
    entry: true
    on_enter:
      move_story: In Progress
      inject: start
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := workflow.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if workflow.Integration != "shortcut" {
		t.Fatalf("integration = %q, want shortcut", workflow.Integration)
	}
	if workflow.Workspace != "eng" {
		t.Fatalf("workspace = %q, want eng", workflow.Workspace)
	}
	if workflow.TriggerStatus != "Todo" {
		t.Fatalf("trigger status = %q, want Todo", workflow.TriggerStatus)
	}
}

func TestWorkflowV1CronTriggerValidates(t *testing.T) {
	data := []byte(`
schema_version: v1
name: dependency-update
trigger:
  cron:
    schedule: "0 9 * * 1"
    timezone: America/Chicago
    overlap_policy: skip
    timeout: 2h
stages:
  - id: working
    entry: true
    on_enter:
      inject: start
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := workflow.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if workflow.Integration != "cron" {
		t.Fatalf("integration = %q, want cron", workflow.Integration)
	}
	if !strings.Contains(workflow.PipelineYAML, "stages:") {
		t.Fatalf("pipeline yaml did not contain stages: %q", workflow.PipelineYAML)
	}
}

func TestWorkflowV1RejectsLegacyFlatTrigger(t *testing.T) {
	data := []byte(`
schema_version: v1
name: github-issue
trigger:
  type: github_issues
  event: issue_labeled
  repositories:
    - elasticclaw/elasticclaw
  states:
    - open
stages:
  - id: working
    entry: true
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	err := workflow.Validate()
	if err == nil {
		t.Fatal("Validate() expected error for legacy flat trigger")
	}
	want := `workflow "github-issue": trigger must define exactly one source`
	if err.Error() != want {
		t.Fatalf("Validate() error = %v, want %s", err, want)
	}
}

func TestWorkflowV1TriggerSourceCountError(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "no source",
			yaml: `
schema_version: v1
name: github-issue
trigger: {}
stages:
  - id: working
    entry: true
`,
		},
		{
			name: "multiple sources",
			yaml: `
schema_version: v1
name: github-issue
trigger:
  github_issues:
    event: issue_labeled
  linear:
    event: status_changed
    states:
      - Todo
stages:
  - id: working
    entry: true
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var workflow WorkflowConfig
			if err := yaml.Unmarshal([]byte(tt.yaml), &workflow); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			err := workflow.Validate()
			if err == nil {
				t.Fatal("Validate() expected error")
			}
			want := `workflow "github-issue": trigger must define exactly one source`
			if err.Error() != want {
				t.Fatalf("Validate() error = %v, want %s", err, want)
			}
		})
	}
}

func TestWorkflowConfigRejectsJobsKey(t *testing.T) {
	data := []byte(`
schema_version: v1
name: github-issue
jobs:
  - id: working
    entry: true
`)

	var workflow WorkflowConfig
	err := yaml.Unmarshal(data, &workflow)
	if err == nil {
		t.Fatal("yaml.Unmarshal() expected error for jobs key")
	}
	if !strings.Contains(err.Error(), `rename it to "stages"`) {
		t.Fatalf("yaml.Unmarshal() error = %v, want stages guidance", err)
	}
}

func TestNormalizeWorkflowPreservesInitialPlan(t *testing.T) {
	for _, setting := range []string{"", "initial_plan: true\n", "initial_plan: false\n"} {
		t.Run(strings.TrimSpace(setting), func(t *testing.T) {
			var workflow WorkflowConfig
			if err := yaml.Unmarshal([]byte(setting+"name: plan-test\nstages:\n  - id: preflight\n    entry: true\n"), &workflow); err != nil {
				t.Fatal(err)
			}
			if err := NormalizeWorkflowConfig(&workflow); err != nil {
				t.Fatal(err)
			}
			var roundTrip WorkflowConfig
			if err := yaml.Unmarshal([]byte(workflow.PipelineYAML), &roundTrip); err != nil {
				t.Fatal(err)
			}
			if setting == "" {
				if roundTrip.InitialPlan != nil {
					t.Fatal("omitted initial_plan must remain unset")
				}
			} else if roundTrip.InitialPlan == nil || *roundTrip.InitialPlan != *workflow.InitialPlan {
				t.Fatalf("initial_plan lost during normalization: %s", workflow.PipelineYAML)
			}
		})
	}
}

func TestWorkflowConfigAcceptsMaintenanceRunKind(t *testing.T) {
	// Hub-loaded v2 workflows may set analytics.run_kind: maintenance.
	workflow := &WorkflowConfig{Name: "deps", RunKind: "maintenance"}
	if err := workflow.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestWorkflowNormalizePreservesStageModel(t *testing.T) {
	data := []byte(`
schema_version: v1
name: stage-models
stages:
  - id: plan
    entry: true
    model: anthropic/claude-sonnet-4-6
  - id: implement
    model: ""
  - id: review
    triggers:
      - message_contains: "[DONE]"
  - id: done
    terminal: true
`)
	var workflow WorkflowConfig
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := NormalizeWorkflowConfig(&workflow); err != nil {
		t.Fatalf("normalize: %v", err)
	}

	var stagesOnly struct {
		Stages []WorkflowStage `yaml:"stages"`
	}
	if err := yaml.Unmarshal([]byte(workflow.PipelineYAML), &stagesOnly); err != nil {
		t.Fatalf("unmarshal pipeline yaml: %v", err)
	}
	if len(stagesOnly.Stages) != 4 {
		t.Fatalf("pipeline yaml stages = %+v", stagesOnly.Stages)
	}
	if m := stagesOnly.Stages[0].Model; m == nil || *m != "anthropic/claude-sonnet-4-6" {
		t.Fatalf("plan model after normalize = %v, want anthropic/claude-sonnet-4-6\n%s", m, workflow.PipelineYAML)
	}
	if m := stagesOnly.Stages[1].Model; m == nil || *m != "" {
		t.Fatalf("implement model after normalize = %v, want present-empty\n%s", m, workflow.PipelineYAML)
	}
	for _, i := range []int{2, 3} {
		if m := stagesOnly.Stages[i].Model; m != nil {
			t.Fatalf("stage %q model after normalize = %q, want absent\n%s", stagesOnly.Stages[i].ID, *m, workflow.PipelineYAML)
		}
	}

	// The PipelineYAML-only form (as stored and reloaded) keeps the present-empty
	// model, so save-time validation still rejects it.
	reloaded := WorkflowConfig{Name: workflow.Name, PipelineYAML: workflow.PipelineYAML}
	err := reloaded.Validate()
	if err == nil || !strings.Contains(err.Error(), `"implement"`) || !strings.Contains(err.Error(), "model must not be empty") {
		t.Fatalf("Validate on normalized PipelineYAML error = %v, want present-empty rejection naming implement", err)
	}
}
