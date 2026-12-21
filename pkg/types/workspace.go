package types

import (
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

// WorkspaceConfig defines a persisted workspace. Workflows live beside this
// file in external storage and are loaded into Workflows at API boundaries.
type WorkspaceConfig struct {
	SchemaVersion  string               `yaml:"schema_version,omitempty" json:"schemaVersion,omitempty"`
	Name           string               `yaml:"name" json:"name"`
	Repositories   RepositoryAccessList `yaml:"repositories,omitempty" json:"repositories,omitempty"`
	Env            WorkspaceEnv         `yaml:"env,omitempty" json:"env,omitempty"`
	Secrets        []string             `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	WebhookSecrets []string             `yaml:"webhook_secrets,omitempty" json:"webhookSecrets,omitempty"`
	Workflows      []*WorkflowConfig    `yaml:"-" json:"workflows,omitempty"`
	Files          map[string]string    `yaml:"-" json:"files,omitempty"`
	SessionResume  *SessionResumeConfig `yaml:"session_resume,omitempty" json:"sessionResume,omitempty"`
}

// SessionResumeConfig tunes recovery prompts after a lost or interrupted session.
// Unconfigured prompts use the default git-based state check.
type SessionResumeConfig struct {
	// ReadFiles are workspace-relative files the agent should read first.
	ReadFiles []string `yaml:"read_files,omitempty" json:"readFiles,omitempty"`
	// StateCheck replaces the default git status / git log recovery instruction.
	StateCheck string `yaml:"state_check,omitempty" json:"stateCheck,omitempty"`
}

// WorkflowConfig is the persisted workflow schema.
type WorkflowConfig struct {
	SchemaVersion       string               `yaml:"schema_version,omitempty" json:"schemaVersion,omitempty"`
	Name                string               `yaml:"name" json:"name"`
	RawConfig           string               `yaml:"-" json:"rawConfig,omitempty"`
	Enabled             *bool                `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Integration         string               `yaml:"integration,omitempty" json:"integration,omitempty"`
	Workspace           string               `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Team                string               `yaml:"team,omitempty" json:"team,omitempty"`
	TriggerStatus       string               `yaml:"trigger_status,omitempty" json:"trigger_status,omitempty"`
	WorkingStatus       string               `yaml:"working_status,omitempty" json:"working_status,omitempty"`
	FinishedStatus      string               `yaml:"finished_status,omitempty" json:"finished_status,omitempty"`
	TerminateOnLeave    bool                 `yaml:"terminate_on_leave,omitempty" json:"terminate_on_leave,omitempty"`
	Provider            string               `yaml:"provider,omitempty" json:"provider,omitempty"`
	NamePattern         string               `yaml:"name_pattern,omitempty" json:"name_pattern,omitempty"`
	Tags                []string             `yaml:"tags,omitempty" json:"tags,omitempty"`
	Color               string               `yaml:"color,omitempty" json:"color,omitempty"`
	RunKind             string               `yaml:"run_kind,omitempty" json:"run_kind,omitempty"`
	AnalyticsEnabled    *bool                `yaml:"analytics_enabled,omitempty" json:"analytics_enabled,omitempty"`
	RequiresPR          *bool                `yaml:"requires_pr,omitempty" json:"requires_pr,omitempty"`
	Labels              []string             `yaml:"labels,omitempty" json:"labels,omitempty"`
	ExcludeLabels       []string             `yaml:"exclude_labels,omitempty" json:"exclude_labels,omitempty"`
	AssignedTo          string               `yaml:"assigned_to,omitempty" json:"assigned_to,omitempty"`
	AllowedLabelers     []string             `yaml:"allowed_labelers,omitempty" json:"allowed_labelers,omitempty"`
	SecretRefs          map[string]string    `yaml:"secret_refs,omitempty" json:"secret_refs,omitempty"`
	Volumes             []WorkflowVolume     `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	Inputs              []FactoryInput       `yaml:"inputs,omitempty" json:"inputs,omitempty"`
	ConcurrencyGroup    string               `yaml:"concurrency_group,omitempty" json:"concurrency_group,omitempty"`
	EnableManualTrigger bool                 `yaml:"enable_manual_trigger,omitempty" json:"enable_manual_trigger,omitempty"`
	Repos               []string             `yaml:"repos,omitempty" json:"repos,omitempty"`
	TriggerRepos        []string             `yaml:"trigger_repos,omitempty" json:"trigger_repos,omitempty"`
	Trigger             *WorkflowTrigger     `yaml:"trigger,omitempty" json:"trigger,omitempty"`
	InitialPlan         *bool                `yaml:"initial_plan,omitempty" json:"initialPlan,omitempty"`
	Stages              []WorkflowStage      `yaml:"stages,omitempty" json:"stages,omitempty"`
	PipelineYAML        string               `yaml:"pipeline_yaml,omitempty" json:"pipelineYAML,omitempty"`
	SessionResume       *SessionResumeConfig `yaml:"session_resume,omitempty" json:"sessionResume,omitempty"`
}

// WorkflowVolume declares a hub-managed artifact-backed directory attached to
// claws created by a workflow.
type WorkflowVolume struct {
	Name   string `yaml:"name" json:"name"`
	Source string `yaml:"source" json:"source"`
	Mount  string `yaml:"mount" json:"mount"`
	Mode   string `yaml:"mode,omitempty" json:"mode,omitempty"`
}

// UnmarshalYAML rejects removed workflow keys so old workflow files fail loudly
// instead of silently loading without runtime stages.
func (w *WorkflowConfig) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(value.Content); i += 2 {
			if value.Content[i].Value == "jobs" {
				return fmt.Errorf("workflow uses removed key %q; rename it to %q", "jobs", "stages")
			}
		}
	}
	type workflowConfig WorkflowConfig
	var decoded workflowConfig
	if err := value.Decode(&decoded); err != nil {
		return err
	}
	*w = WorkflowConfig(decoded)
	return nil
}

// WorkflowTrigger defines the event source and filters for a workflow.
type WorkflowTrigger struct {
	GitHubIssues *GitHubIssuesWorkflowTrigger `yaml:"github_issues,omitempty" json:"github_issues,omitempty"`
	Linear       *LinearWorkflowTrigger       `yaml:"linear,omitempty" json:"linear,omitempty"`
	Shortcut     *ShortcutWorkflowTrigger     `yaml:"shortcut,omitempty" json:"shortcut,omitempty"`
	Jira         *JiraWorkflowTrigger         `yaml:"jira,omitempty" json:"jira,omitempty"`
	Cron         *CronWorkflowTrigger         `yaml:"cron,omitempty" json:"cron,omitempty"`
}

// CronWorkflowTrigger defines a cron-based schedule for a workflow.
type CronWorkflowTrigger struct {
	Schedule      string `yaml:"schedule" json:"schedule"`                                 // cron expression, e.g. "0 9 * * 1"
	Timezone      string `yaml:"timezone,omitempty" json:"timezone,omitempty"`             // IANA timezone, e.g. "America/Chicago"
	OverlapPolicy string `yaml:"overlap_policy,omitempty" json:"overlap_policy,omitempty"` // skip, queue, parallel (default: skip)
	Timeout       string `yaml:"timeout,omitempty" json:"timeout,omitempty"`               // e.g. "2h", "30m"
}

// WorkflowRun represents a single execution of a workflow.
type WorkflowRun struct {
	ID            string                 `json:"id"`
	TenantID      string                 `json:"tenant_id,omitempty"`
	WorkflowName  string                 `json:"workflow_name"`
	WorkspaceName string                 `json:"workspace_name"`
	TriggerType   string                 `json:"trigger_type"`     // "cron", "manual"
	Status        string                 `json:"status"`           // "pending", "running", "completed", "failed", "skipped", "timed_out", "canceled"
	Result        string                 `json:"result,omitempty"` // "success", "failure", "skipped", "timed_out", "canceled"
	ClawID        string                 `json:"claw_id,omitempty"`
	RunContext    map[string]interface{} `json:"run_context,omitempty"`
	StartedAt     *time.Time             `json:"started_at,omitempty"`
	FinishedAt    *time.Time             `json:"finished_at,omitempty"`
	CreatedAt     time.Time              `json:"created_at"`
}

type GitHubIssuesWorkflowTrigger struct {
	Event               string   `yaml:"event,omitempty" json:"event,omitempty"`
	Repositories        []string `yaml:"repositories,omitempty" json:"repositories,omitempty"`
	ExcludeRepositories []string `yaml:"exclude_repositories,omitempty" json:"exclude_repositories,omitempty"`
	States              []string `yaml:"states,omitempty" json:"states,omitempty"`
	Labels              []string `yaml:"labels,omitempty" json:"labels,omitempty"`
	ExcludeLabels       []string `yaml:"exclude_labels,omitempty" json:"exclude_labels,omitempty"`
	Labelers            []string `yaml:"labelers,omitempty" json:"labelers,omitempty"`
	AssignedTo          string   `yaml:"assigned_to,omitempty" json:"assigned_to,omitempty"`
	AgentStatusError    string   `yaml:"agent_status_error,omitempty" json:"agent_status_error,omitempty"`
}

type LinearWorkflowTrigger struct {
	Event            string   `yaml:"event,omitempty" json:"event,omitempty"`
	Workspace        string   `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Team             string   `yaml:"team,omitempty" json:"team,omitempty"`
	Projects         []string `yaml:"projects,omitempty" json:"projects,omitempty"`
	States           []string `yaml:"states,omitempty" json:"states,omitempty"`
	Labels           []string `yaml:"labels,omitempty" json:"labels,omitempty"`
	ExcludeLabels    []string `yaml:"exclude_labels,omitempty" json:"exclude_labels,omitempty"`
	AssignedTo       string   `yaml:"assigned_to,omitempty" json:"assigned_to,omitempty"`
	AgentStatusError string   `yaml:"agent_status_error,omitempty" json:"agent_status_error,omitempty"`
}

type ShortcutWorkflowTrigger struct {
	Event            string   `yaml:"event,omitempty" json:"event,omitempty"`
	Workspace        string   `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	States           []string `yaml:"states,omitempty" json:"states,omitempty"`
	Labels           []string `yaml:"labels,omitempty" json:"labels,omitempty"`
	ExcludeLabels    []string `yaml:"exclude_labels,omitempty" json:"exclude_labels,omitempty"`
	AssignedTo       string   `yaml:"assigned_to,omitempty" json:"assigned_to,omitempty"`
	AgentStatusError string   `yaml:"agent_status_error,omitempty" json:"agent_status_error,omitempty"`
}

type JiraWorkflowTrigger struct {
	Event            string   `yaml:"event,omitempty" json:"event,omitempty"`
	Workspace        string   `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Projects         []string `yaml:"projects,omitempty" json:"projects,omitempty"`
	States           []string `yaml:"states,omitempty" json:"states,omitempty"`
	Labels           []string `yaml:"labels,omitempty" json:"labels,omitempty"`
	ExcludeLabels    []string `yaml:"exclude_labels,omitempty" json:"exclude_labels,omitempty"`
	AssignedTo       string   `yaml:"assigned_to,omitempty" json:"assigned_to,omitempty"`
	AgentStatusError string   `yaml:"agent_status_error,omitempty" json:"agent_status_error,omitempty"`
}

// WorkflowStage is one step in a workflow state machine. It intentionally mirrors
// the persisted pipeline stage shape without making pkg/types depend on hub.
// Trigger maps preserve message_contains and its optional from (string or list)
// through normalization into PipelineYAML.
type WorkflowStage struct {
	ID         string                   `yaml:"id" json:"id"`
	Label      string                   `yaml:"label,omitempty" json:"label,omitempty"`
	Entry      bool                     `yaml:"entry,omitempty" json:"entry,omitempty"`
	Terminal   bool                     `yaml:"terminal,omitempty" json:"terminal,omitempty"`
	Triggers   []map[string]interface{} `yaml:"triggers,omitempty" json:"triggers,omitempty"`
	OnEnter    map[string]interface{}   `yaml:"on_enter,omitempty" json:"onEnter,omitempty"`
	SkipIf     map[string]interface{}   `yaml:"skip_if,omitempty" json:"skipIf,omitempty"`
	SkipUnless map[string]interface{}   `yaml:"skip_unless,omitempty" json:"skipUnless,omitempty"`
	Gate       map[string]interface{}   `yaml:"gate,omitempty" json:"gate,omitempty"`
	// PlanGate marks this stage as deterministic plan approval. Must survive
	// NormalizeWorkflowConfig re-marshal into PipelineYAML or freeform plan
	// approval incorrectly stays on for workflows that set plan_gate: true.
	PlanGate bool `yaml:"plan_gate,omitempty" json:"planGate,omitempty"`
	// Model is the optional `provider/model` of this stage. A pointer keeps an
	// explicit `model: ""` distinguishable from an absent key so save-time
	// validation can reject it, and the field must exist here so it survives the
	// NormalizeWorkflowConfig re-marshal into PipelineYAML.
	Model *string `yaml:"model,omitempty" json:"model,omitempty"`
}

func (w *WorkspaceConfig) Validate() error {
	if w == nil {
		return fmt.Errorf("workspace config is nil")
	}
	if w.Name == "" {
		return fmt.Errorf("workspace name is required")
	}
	if err := validateRepositoryAccessList("repositories", w.Repositories, true); err != nil {
		return fmt.Errorf("workspace %q: %w", w.Name, err)
	}
	if err := validateSessionResume("workspace", w.Name, w.SessionResume); err != nil {
		return err
	}
	for _, workflow := range w.Workflows {
		if workflow == nil {
			return fmt.Errorf("workspace %q: workflow cannot be nil", w.Name)
		}
		if err := workflow.Validate(); err != nil {
			return fmt.Errorf("workspace %q: %w", w.Name, err)
		}
	}
	return nil
}
