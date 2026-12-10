package v2

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// Workflow is the authored workflow v2 document (issue #544).
type Workflow struct {
	SchemaVersion interface{}                `yaml:"schema_version" json:"schema_version"`
	Name          string                     `yaml:"name" json:"name"`
	Enabled       bool                       `yaml:"enabled" json:"enabled"`
	ManualTrigger bool                       `yaml:"manual_trigger,omitempty" json:"manual_trigger,omitempty"`
	InitialState  string                     `yaml:"initial_state" json:"initial_state"`
	States        map[string]State           `yaml:"states" json:"states"`
	Transitions   map[string]Transition      `yaml:"transitions,omitempty" json:"transitions,omitempty"`
	Commands      map[string]Command         `yaml:"commands,omitempty" json:"commands,omitempty"`
	CI            *WorkflowCI                `yaml:"ci,omitempty" json:"ci,omitempty"`
	Review        *WorkflowReview            `yaml:"review,omitempty" json:"review,omitempty"`
	Delivery      *WorkflowDelivery          `yaml:"delivery,omitempty" json:"delivery,omitempty"`
	Events        map[string]EventDefinition `yaml:"events,omitempty" json:"events,omitempty"`
	Analytics     *WorkflowAnalytics         `yaml:"analytics,omitempty" json:"analytics,omitempty"`
	Trigger       *WorkflowTrigger           `yaml:"trigger,omitempty" json:"trigger,omitempty"`
	Raw           map[string]interface{}     `yaml:"-" json:"-"`
}

// WorkflowAnalytics overrides the default code-task analytics contract.
type WorkflowAnalytics struct {
	RunKind    string `yaml:"run_kind,omitempty" json:"run_kind,omitempty"`
	RequiresPR *bool  `yaml:"requires_pr,omitempty" json:"requires_pr,omitempty"`
	Enabled    *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// TerminalOutcome is an explicit result independent of the authored state name.
type TerminalOutcome string

const (
	OutcomeDelivered TerminalOutcome = "delivered"
	OutcomeNoChanges TerminalOutcome = "no_changes"
	OutcomeClosed    TerminalOutcome = "closed"
	OutcomeFailed    TerminalOutcome = "failed"
	OutcomeCancelled TerminalOutcome = "cancelled"
)

// IsTerminalOutcome reports whether outcome is one of the known terminal outcomes.
func IsTerminalOutcome(outcome TerminalOutcome) bool {
	switch outcome {
	case OutcomeDelivered, OutcomeNoChanges, OutcomeClosed, OutcomeFailed, OutcomeCancelled:
		return true
	default:
		return false
	}
}

// WorkflowTrigger declares how the hub may create new runs outside the state
// machine. Currently only cron schedules are supported, matching v1 behavior.
type WorkflowTrigger struct {
	Cron *CronTrigger `yaml:"cron,omitempty" json:"cron,omitempty"`
}

// CronTrigger is a v1-compatible cron schedule for workflow v2.
type CronTrigger struct {
	Schedule      string `yaml:"schedule" json:"schedule"`
	Timezone      string `yaml:"timezone,omitempty" json:"timezone,omitempty"`
	OverlapPolicy string `yaml:"overlap_policy,omitempty" json:"overlap_policy,omitempty"`
	Timeout       string `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

// State is an explicit workflow state.
type State struct {
	Description string                 `yaml:"description,omitempty" json:"description,omitempty"`
	Phase       DisplayPhase           `yaml:"phase,omitempty" json:"phase,omitempty"`
	Outcome     TerminalOutcome        `yaml:"outcome,omitempty" json:"outcome,omitempty"`
	Terminal    bool                   `yaml:"terminal,omitempty" json:"terminal,omitempty"`
	Invariant   map[string]interface{} `yaml:"invariant,omitempty" json:"invariant,omitempty"`
	OnEnter     *StateActions          `yaml:"on_enter,omitempty" json:"on_enter,omitempty"`
	// Model is the optional `provider/model` of this state. A pointer keeps an
	// explicit `model: ""` distinguishable from an absent key.
	Model *string `yaml:"model,omitempty" json:"model,omitempty"`
}

// StageModels returns the `model` of every state, sorted by state name.
func (wf *Workflow) StageModels() []types.StageModelRef {
	if wf == nil || len(wf.States) == 0 {
		return nil
	}
	names := make([]string, 0, len(wf.States))
	for name := range wf.States {
		names = append(names, name)
	}
	sort.Strings(names)
	refs := make([]types.StageModelRef, len(names))
	for i, name := range names {
		st := wf.States[name]
		refs[i] = types.StageModelRef{StageID: name, Terminal: st.Terminal, Present: st.Model != nil}
		if st.Model != nil {
			refs[i].Model = *st.Model
		}
	}
	return refs
}

// DisplayPhase is the stable product-level lifecycle shown to operators. The
// authored state graph may be arbitrarily detailed and may loop between phases.
type DisplayPhase string

const (
	PhaseSetup   DisplayPhase = "setup"
	PhaseContext DisplayPhase = "context"
	PhasePlan    DisplayPhase = "plan"
	PhaseBuild   DisplayPhase = "build"
	PhaseTest    DisplayPhase = "test"
	PhasePR      DisplayPhase = "pr"
	PhaseReview  DisplayPhase = "review"
	PhaseDone    DisplayPhase = "done"
)

// IsDisplayPhase reports whether phase belongs to the stable product lifecycle.
func IsDisplayPhase(phase DisplayPhase) bool {
	switch phase {
	case PhaseSetup, PhaseContext, PhasePlan, PhaseBuild, PhaseTest, PhasePR, PhaseReview, PhaseDone:
		return true
	default:
		return false
	}
}

// StateActions are effects/asserts run on state entry.
type StateActions struct {
	Assert  map[string]interface{}   `yaml:"assert,omitempty" json:"assert,omitempty"`
	Effects []map[string]interface{} `yaml:"effects,omitempty" json:"effects,omitempty"`
	Set     map[string]interface{}   `yaml:"set,omitempty" json:"set,omitempty"`
}

// Transition is a named legal edge in the state graph.
type Transition struct {
	From    interface{}              `yaml:"from" json:"from"` // string or []string
	On      string                   `yaml:"on,omitempty" json:"on,omitempty"`
	When    map[string]interface{}   `yaml:"when,omitempty" json:"when,omitempty"`
	To      string                   `yaml:"to" json:"to"`
	Assert  map[string]interface{}   `yaml:"assert,omitempty" json:"assert,omitempty"`
	Set     map[string]interface{}   `yaml:"set,omitempty" json:"set,omitempty"`
	Effects []map[string]interface{} `yaml:"effects,omitempty" json:"effects,omitempty"`
}

// Command is an authenticated operator/request edge.
type Command struct {
	From          interface{} `yaml:"from" json:"from"` // string or []string
	To            string      `yaml:"to" json:"to"`
	RequireReason bool        `yaml:"require_reason,omitempty" json:"require_reason,omitempty"`
}

// WorkflowCI holds CI policies that reference workspace pipelines by name.
type WorkflowCI struct {
	Policies map[string]Policy `yaml:"policies,omitempty" json:"policies,omitempty"`
}

// WorkflowReview holds review policies that reference workspace review connections.
type WorkflowReview struct {
	Policies map[string]Policy `yaml:"policies,omitempty" json:"policies,omitempty"`
}

// WorkflowDelivery declares aggregate constraints over the run-owned,
// delivery collection. Repository authority comes exclusively from the workspace.
type WorkflowDelivery struct {
	PullRequests *PullRequestDelivery `yaml:"pull_requests,omitempty" json:"pull_requests,omitempty"`
}

// PullRequestDelivery applies named CI/review policies to every active,
// hub-verified PR and defines when that aggregate can complete.
type PullRequestDelivery struct {
	Branches     []PullRequestBranch `yaml:"branches,omitempty" json:"branches,omitempty"`
	Required     bool                `yaml:"required,omitempty" json:"required,omitempty"`
	Minimum      int                 `yaml:"minimum,omitempty" json:"minimum,omitempty"`
	CIPolicy     string              `yaml:"ci_policy,omitempty" json:"ci_policy,omitempty"`
	ReviewPolicy string              `yaml:"review_policy,omitempty" json:"review_policy,omitempty"`
	Completion   string              `yaml:"completion,omitempty" json:"completion,omitempty"`
}

// PullRequestBranch selects head branches within a workspace repository.
type PullRequestBranch struct {
	Repository string `yaml:"repository" json:"repository"`
	Pattern    string `yaml:"pattern" json:"pattern"`
}

// MatchesBranch uses slash-separated Go path globs; * does not cross a slash.
func (d *PullRequestDelivery) MatchesBranch(repository, branch string) bool {
	if d == nil {
		return false
	}
	for _, rule := range d.Branches {
		if rule.Repository == repository {
			if matched, _ := path.Match(rule.Pattern, branch); matched {
				return true
			}
		}
	}
	return false
}

const DeliveryCompletionAllMerged = "all_merged"

// Policy is a composable all/any/not policy tree. Leaf nodes reference
// pipeline/connection names; structure is intentionally loose at parse time
// and validated for known resource refs.
type Policy map[string]interface{}

// EventDefinition holds custom event clauses for one event type.
type EventDefinition struct {
	Clauses []EventClause `yaml:"clauses,omitempty" json:"clauses,omitempty"`
}

// EventClause is a state-scoped custom reaction with restricted predicates.
type EventClause struct {
	From    interface{}              `yaml:"from,omitempty" json:"from,omitempty"` // string or []string; required (conservative)
	When    map[string]interface{}   `yaml:"when,omitempty" json:"when,omitempty"`
	Assert  map[string]interface{}   `yaml:"assert,omitempty" json:"assert,omitempty"`
	Set     map[string]interface{}   `yaml:"set,omitempty" json:"set,omitempty"`
	Effects []map[string]interface{} `yaml:"effects,omitempty" json:"effects,omitempty"`
	Ignore  bool                     `yaml:"ignore,omitempty" json:"ignore,omitempty"`
}

// ResolvedWorkflow is a validated workflow plus its content revision.
type ResolvedWorkflow struct {
	Workflow *Workflow
	Revision ContentDigest
}

// FromStates expands a from field (string or []string) into state names.
func FromStates(from interface{}) ([]string, error) {
	switch v := from.(type) {
	case nil:
		return nil, fmt.Errorf("from is required")
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("from cannot be empty")
		}
		return []string{v}, nil
	case []interface{}:
		out := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, fmt.Errorf("from[%d] must be a non-empty string", i)
			}
			out = append(out, s)
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("from cannot be empty")
		}
		return out, nil
	case []string:
		if len(v) == 0 {
			return nil, fmt.Errorf("from cannot be empty")
		}
		return v, nil
	default:
		return nil, fmt.Errorf("from must be a string or list of strings")
	}
}
