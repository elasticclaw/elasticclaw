package types

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/robfig/cron/v3"
)

// Valid colors for claw cards
var validColors = map[string]bool{
	"slate": true, "red": true, "orange": true, "amber": true,
	"lime": true, "green": true, "emerald": true, "teal": true,
	"cyan": true, "sky": true, "blue": true, "indigo": true,
	"violet": true, "purple": true, "pink": true, "rose": true,
}

// Valid integration types
var validIntegrations = map[string]bool{
	"linear": true, "shortcut": true, "github-issues": true, "jira": true, "github": true, "external": true,
}

// Valid workflow integration types. Cron is workflow-only; factories still use
// validIntegrations above.
var validWorkflowIntegrations = buildWorkflowIntegrations()

func buildWorkflowIntegrations() map[string]bool {
	integrations := make(map[string]bool, len(validIntegrations)+1)
	for integration := range validIntegrations {
		integrations[integration] = true
	}
	integrations["cron"] = true
	return integrations
}

// Valid provider types
var validProviders = map[string]bool{
	"replicated": true, "daytona": true, "exedev": true, "docker": true, "lambda-microvms": true,
}

const validProviderList = "replicated, daytona, exedev, docker, lambda-microvms"

// Valid MCP sources
var validMCPSources = map[string]bool{
	"npx": true, "uvx": true, "smithery": true, "docker": true, "sse": true,
}

// Valid factory input types
var validFactoryInputTypes = map[string]bool{
	"string": true, "number": true, "bool": true, "enum": true,
}

var validTaskRunKinds = map[string]bool{
	"code_task": true, "pr_task": true, "maintenance": true,
}

// Valid GitHub trigger actions
var validGitHubTriggerActions = map[string]bool{
	"opened": true, "synchronize": true, "reopened": true, "closed": true,
}

// Valid GitHub trigger types
var validGitHubTriggerTypes = map[string]bool{
	"pull_request": true, "issue": true,
}

// Valid external trigger sources
var validExternalTriggerSources = map[string]bool{
	"github-release": true, "generic-webhook": true,
}

// Valid cron overlap policies
var validCronOverlapPolicies = map[string]bool{
	"skip": true, "queue": true, "parallel": true,
}

// repoRegex validates owner/repo format
var repoRegex = regexp.MustCompile(`^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$`)
var repoWildcardRegex = regexp.MustCompile(`^[a-zA-Z0-9_.-]+/\*$`)

// namePatternRegex validates that name_pattern only contains allowed placeholders.
// Allows multiple placeholders separated by literal characters, e.g. {issue_id}-{title}.
var namePatternRegex = regexp.MustCompile(`^([a-zA-Z0-9_-]*\{[a-zA-Z0-9_]+\})*[a-zA-Z0-9_-]*$`)
var volumeNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func validateRunKind(entityType, entityName, runKind string) error {
	if runKind != "" && !validTaskRunKinds[runKind] {
		return fmt.Errorf("%s %q: invalid run_kind %q (must be one of: code_task, pr_task, maintenance)", entityType, entityName, runKind)
	}
	return nil
}

// Validate validates a FactoryConfig and returns an error if invalid.
func (f *FactoryConfig) Validate() error {
	if f == nil {
		return fmt.Errorf("factory config is nil")
	}

	// Name is required
	if strings.TrimSpace(f.Name) == "" {
		return fmt.Errorf("factory name is required")
	}

	// Integration is required and must be valid
	if f.Integration == "" {
		return fmt.Errorf("factory %q: integration is required", f.Name)
	}
	if !validIntegrations[f.Integration] {
		return fmt.Errorf("factory %q: invalid integration %q (must be one of: linear, shortcut, github-issues, jira, github, external)", f.Name, f.Integration)
	}

	// Template is required
	if strings.TrimSpace(f.Template) == "" {
		return fmt.Errorf("factory %q: template is required", f.Name)
	}

	// Validate color if provided
	if f.Color != "" && !validColors[f.Color] {
		return fmt.Errorf("factory %q: invalid color %q", f.Name, f.Color)
	}
	if err := validateRunKind("factory", f.Name, f.RunKind); err != nil {
		return err
	}
	if err := validateLabelList("factory", f.Name, "exclude_labels", f.ExcludeLabels); err != nil {
		return err
	}

	// Validate name_pattern if provided
	if f.NamePattern != "" && !namePatternRegex.MatchString(f.NamePattern) {
		return fmt.Errorf("factory %q: invalid name_pattern %q (must contain only alphanumeric, hyphens, underscores, and {placeholders})", f.Name, f.NamePattern)
	}

	// Validate provider if provided
	if f.Provider != "" && !validProviders[f.Provider] {
		return fmt.Errorf("factory %q: invalid provider %q (must be one of: %s)", f.Name, f.Provider, validProviderList)
	}

	// Validate inputs
	for i, input := range f.Inputs {
		if err := validateFactoryInput(f.Name, i, input); err != nil {
			return err
		}
	}

	// Validate GitHub-specific fields for github integration
	if f.Integration == "github" {
		if f.Trigger == nil && !f.EnableManualTrigger {
			return fmt.Errorf("factory %q: trigger is required for github integration (or set enable_manual_trigger: true)", f.Name)
		}
		if f.Trigger != nil {
			if err := validateGitHubTrigger(f.Name, f.Trigger); err != nil {
				return err
			}
		}
	}

	// Validate external trigger fields for external integration
	if f.Integration == "external" {
		if f.ExternalTrigger == nil && !f.EnableManualTrigger {
			return fmt.Errorf("factory %q: external_trigger is required for external integration (or set enable_manual_trigger: true)", f.Name)
		}
		if f.ExternalTrigger != nil {
			if err := validateExternalTrigger(f.Name, f.ExternalTrigger); err != nil {
				return err
			}
		}
	}

	// Validate repos format if provided
	for i, repo := range f.Repos {
		if repo == "" {
			return fmt.Errorf("factory %q: repos[%d] cannot be empty", f.Name, i)
		}
		// Allow wildcard patterns like "owner/*"
		if !validRepoSelector(repo) {
			return fmt.Errorf("factory %q: repos[%d] invalid format %q (expected owner/repo or owner/*)", f.Name, i, repo)
		}
	}
	for i, repo := range f.TriggerRepos {
		if repo == "" {
			return fmt.Errorf("factory %q: trigger_repos[%d] cannot be empty", f.Name, i)
		}
		if !validRepoSelector(repo) {
			return fmt.Errorf("factory %q: trigger_repos[%d] invalid format %q (expected owner/repo or owner/*)", f.Name, i, repo)
		}
	}
	for i, project := range f.Projects {
		if strings.TrimSpace(project) == "" {
			return fmt.Errorf("factory %q: projects[%d] cannot be empty", f.Name, i)
		}
	}

	if err := validateWorkflowTriggerSources(nil, f.PipelineYAML); err != nil {
		return fmt.Errorf("factory %q: %w", f.Name, err)
	}

	return nil
}

// Validate validates a WorkflowConfig and returns an error if invalid.
func (w *WorkflowConfig) Validate() error {
	if w == nil {
		return fmt.Errorf("workflow config is nil")
	}
	if strings.TrimSpace(w.Name) == "" {
		return fmt.Errorf("workflow name is required")
	}
	if err := validateSessionResume("workflow", w.Name, w.SessionResume); err != nil {
		return err
	}
	if w.Integration != "" && !validWorkflowIntegrations[w.Integration] {
		return fmt.Errorf("workflow %q: invalid integration %q (must be one of: linear, shortcut, github-issues, jira, github, external, cron)", w.Name, w.Integration)
	}
	if w.Color != "" && !validColors[w.Color] {
		return fmt.Errorf("workflow %q: invalid color %q", w.Name, w.Color)
	}
	if err := validateRunKind("workflow", w.Name, w.RunKind); err != nil {
		return err
	}
	if err := validateLabelList("workflow", w.Name, "exclude_labels", w.ExcludeLabels); err != nil {
		return err
	}
	if w.NamePattern != "" && !namePatternRegex.MatchString(w.NamePattern) {
		return fmt.Errorf("workflow %q: invalid name_pattern %q (must contain only alphanumeric, hyphens, underscores, and {placeholders})", w.Name, w.NamePattern)
	}
	if w.Provider != "" && !validProviders[w.Provider] {
		return fmt.Errorf("workflow %q: invalid provider %q (must be one of: %s)", w.Name, w.Provider, validProviderList)
	}
	if w.Trigger != nil {
		if err := validateWorkflowTrigger(w.Name, w.Trigger); err != nil {
			return err
		}
	}
	for i, repo := range w.Repos {
		if repo == "" {
			return fmt.Errorf("workflow %q: repos[%d] cannot be empty", w.Name, i)
		}
		if !validRepoSelector(repo) {
			return fmt.Errorf("workflow %q: repos[%d] invalid format %q (expected owner/repo or owner/*)", w.Name, i, repo)
		}
	}
	if workflowTriggerReposAreRepoSelectors(w) {
		for i, repo := range w.TriggerRepos {
			if repo == "" {
				return fmt.Errorf("workflow %q: trigger_repos[%d] cannot be empty", w.Name, i)
			}
			if !validRepoSelector(repo) {
				return fmt.Errorf("workflow %q: trigger_repos[%d] invalid format %q (expected owner/repo or owner/*)", w.Name, i, repo)
			}
		}
	}
	for i, input := range w.Inputs {
		if err := validateFactoryInput(w.Name, i, input); err != nil {
			return err
		}
	}
	seenVolumes := map[string]struct{}{}
	for i, volume := range w.Volumes {
		if err := validateWorkflowVolume(w.Name, i, volume, seenVolumes); err != nil {
			return err
		}
	}
	if err := validateWorkflowTriggerSources(w.Stages, w.PipelineYAML); err != nil {
		return fmt.Errorf("workflow %q: %w", w.Name, err)
	}
	for i, stage := range w.Stages {
		if strings.TrimSpace(stage.ID) == "" {
			return fmt.Errorf("workflow %q: stages[%d].id is required", w.Name, i)
		}
	}
	return validateWorkflowStageModels(w)
}

// validateWorkflowStageModels applies the stage `model` rules to the stages of
// w.RawConfig, else w.Stages, else the stages of w.PipelineYAML. A RawConfig
// that does not parse is an error; a PipelineYAML syntax error is already
// reported by validateWorkflowTriggerSources, so it is ignored.
func validateWorkflowStageModels(w *WorkflowConfig) error {
	var refs []StageModelRef
	if strings.TrimSpace(w.RawConfig) != "" {
		// The raw document is what gets persisted and keeps a null `model:` that
		// the typed Stages cannot represent, so it is the authoritative source.
		var err error
		if refs, err = PipelineStageModels(w.RawConfig); err != nil {
			return fmt.Errorf("workflow %q: raw config: %w", w.Name, err)
		}
	} else if len(w.Stages) > 0 {
		refs = make([]StageModelRef, len(w.Stages))
		for i, stage := range w.Stages {
			refs[i] = StageModelRef{StageID: stage.ID, Terminal: stage.Terminal, Present: stage.Model != nil}
			if stage.Model != nil {
				refs[i].Model = *stage.Model
			}
		}
	} else if w.PipelineYAML != "" {
		refs, _ = PipelineStageModels(w.PipelineYAML)
	}
	for i, ref := range refs {
		if !ref.Present {
			continue
		}
		if err := validateStageModelRef(ref); err != nil {
			return fmt.Errorf("workflow %q: stages[%d] %q: model %q: %w", w.Name, i, ref.StageID, ref.Model, err)
		}
	}
	return nil
}

// validateStageModelRef rejects any present model on a terminal stage (even an
// empty one) and otherwise applies ParseStageModel.
func validateStageModelRef(ref StageModelRef) error {
	if ref.Terminal {
		return fmt.Errorf("model is not allowed on terminal stages")
	}
	_, err := ParseStageModel(ref.Model)
	return err
}

func validateSessionResume(scope, name string, cfg *SessionResumeConfig) error {
	if cfg == nil {
		return nil
	}
	if len(cfg.ReadFiles) > 10 {
		return fmt.Errorf("%s %q: session_resume.read_files has more than 10 entries", scope, name)
	}
	for i, file := range cfg.ReadFiles {
		if strings.TrimSpace(file) == "" {
			return fmt.Errorf("%s %q: session_resume.read_files[%d] cannot be empty", scope, name, i)
		}
		if utf8.RuneCountInString(file) > 256 || strings.ContainsAny(file, "\r\n") || strings.HasPrefix(file, "/") {
			return fmt.Errorf("%s %q: session_resume.read_files[%d] is invalid", scope, name, i)
		}
		for _, part := range strings.Split(file, "/") {
			if part == ".." {
				return fmt.Errorf("%s %q: session_resume.read_files[%d] is invalid", scope, name, i)
			}
		}
	}
	if utf8.RuneCountInString(cfg.StateCheck) > 2000 {
		return fmt.Errorf("%s %q: session_resume.state_check exceeds 2000 characters", scope, name)
	}
	return nil
}

func workflowTriggerReposAreRepoSelectors(w *WorkflowConfig) bool {
	if w == nil || len(w.TriggerRepos) == 0 {
		return false
	}
	switch w.Integration {
	case "", "github", "github-issues":
		return true
	default:
		return false
	}
}

func validateWorkflowVolume(workflowName string, index int, volume WorkflowVolume, seen map[string]struct{}) error {
	name := strings.TrimSpace(volume.Name)
	if name == "" {
		return fmt.Errorf("workflow %q: volumes[%d].name is required", workflowName, index)
	}
	if !volumeNameRegex.MatchString(name) {
		return fmt.Errorf("workflow %q: volumes[%d].name %q must contain only alphanumeric, hyphens, or underscores", workflowName, index, volume.Name)
	}
	lowerName := strings.ToLower(name)
	if _, ok := seen[lowerName]; ok {
		return fmt.Errorf("workflow %q: duplicate volume name %q", workflowName, volume.Name)
	}
	seen[lowerName] = struct{}{}
	source := strings.TrimSpace(volume.Source)
	if !strings.HasPrefix(source, "hub://volumes/") || strings.TrimPrefix(source, "hub://volumes/") == "" {
		return fmt.Errorf("workflow %q: volumes[%d].source must use hub://volumes/<name>", workflowName, index)
	}
	mount := strings.TrimSpace(volume.Mount)
	if mount == "" || !strings.HasPrefix(mount, "/") {
		return fmt.Errorf("workflow %q: volumes[%d].mount must be an absolute path outside the repository", workflowName, index)
	}
	if strings.Contains(mount, "..") {
		return fmt.Errorf("workflow %q: volumes[%d].mount must not contain path traversal", workflowName, index)
	}
	if mount == "/" || strings.HasPrefix(mount, "/home/daytona/.openclaw/workspace") || strings.HasPrefix(mount, "/workspace") {
		return fmt.Errorf("workflow %q: volumes[%d].mount must be outside the repository workspace", workflowName, index)
	}
	mountKey := "mount:" + mount
	if _, ok := seen[mountKey]; ok {
		return fmt.Errorf("workflow %q: duplicate volume mount %q", workflowName, mount)
	}
	seen[mountKey] = struct{}{}
	mode := strings.TrimSpace(volume.Mode)
	if mode == "" {
		mode = "ro"
	}
	if mode != "ro" && mode != "rw" {
		return fmt.Errorf("workflow %q: volumes[%d].mode must be ro or rw", workflowName, index)
	}
	return nil
}

func validateWorkflowTrigger(workflowName string, trigger *WorkflowTrigger) error {
	nestedCount := 0
	if trigger.GitHubIssues != nil {
		nestedCount++
	}
	if trigger.Linear != nil {
		nestedCount++
	}
	if trigger.Shortcut != nil {
		nestedCount++
	}
	if trigger.Jira != nil {
		nestedCount++
	}
	if trigger.Cron != nil {
		nestedCount++
	}
	if nestedCount != 1 {
		return fmt.Errorf("workflow %q: trigger must define exactly one source", workflowName)
	}
	if trigger.GitHubIssues != nil {
		return validateGitHubIssuesWorkflowTrigger(workflowName, trigger.GitHubIssues)
	}
	if trigger.Linear != nil {
		return validateLinearWorkflowTrigger(workflowName, trigger.Linear)
	}
	if trigger.Cron != nil {
		return validateCronWorkflowTrigger(workflowName, trigger.Cron)
	}
	if trigger.Jira != nil {
		return validateJiraWorkflowTrigger(workflowName, trigger.Jira)
	}
	return validateShortcutWorkflowTrigger(workflowName, trigger.Shortcut)
}

// ParseCronSchedule parses a cron schedule expression using the canonical
// parser. Both save-time validation and the runtime scheduler go through this
// helper so the set of accepted expressions can never diverge between them.
func ParseCronSchedule(schedule string) (cron.Schedule, error) {
	parser := cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	return parser.Parse(schedule)
}

func validateCronWorkflowTrigger(workflowName string, trigger *CronWorkflowTrigger) error {
	if trigger.Schedule == "" {
		return fmt.Errorf("workflow %q: cron trigger requires schedule", workflowName)
	}
	// Validate cron expression syntax using the same parser as the scheduler.
	if _, err := ParseCronSchedule(trigger.Schedule); err != nil {
		return fmt.Errorf("workflow %q: invalid cron schedule %q: %v", workflowName, trigger.Schedule, err)
	}
	if trigger.OverlapPolicy != "" && !validCronOverlapPolicies[trigger.OverlapPolicy] {
		return fmt.Errorf("workflow %q: invalid cron overlap_policy %q (must be one of: skip, queue, parallel)", workflowName, trigger.OverlapPolicy)
	}
	if trigger.Timezone != "" {
		if _, err := time.LoadLocation(trigger.Timezone); err != nil {
			return fmt.Errorf("workflow %q: invalid cron timezone %q: %v", workflowName, trigger.Timezone, err)
		}
	}
	if trigger.Timeout != "" {
		if _, err := time.ParseDuration(trigger.Timeout); err != nil {
			return fmt.Errorf("workflow %q: invalid cron timeout %q: %v", workflowName, trigger.Timeout, err)
		}
	}
	return nil
}

func validateGitHubIssuesWorkflowTrigger(workflowName string, trigger *GitHubIssuesWorkflowTrigger) error {
	if trigger.Event == "" {
		return fmt.Errorf("workflow %q: trigger.github_issues.event is required", workflowName)
	}
	switch trigger.Event {
	case "issue_labeled", "issue_opened", "issue_reopened", "issue_edited", "issue_assigned", "issue_unassigned":
	default:
		return fmt.Errorf("workflow %q: invalid trigger.github_issues.event %q", workflowName, trigger.Event)
	}
	for i, repo := range trigger.Repositories {
		if repo == "" {
			return fmt.Errorf("workflow %q: trigger.github_issues.repositories[%d] cannot be empty", workflowName, i)
		}
		if !validRepoSelector(repo) {
			return fmt.Errorf("workflow %q: trigger.github_issues.repositories[%d] invalid format %q (expected owner/repo or owner/*)", workflowName, i, repo)
		}
	}
	for i, repo := range trigger.ExcludeRepositories {
		if repo == "" {
			return fmt.Errorf("workflow %q: trigger.github_issues.exclude_repositories[%d] cannot be empty", workflowName, i)
		}
		if !validRepoSelector(repo) {
			return fmt.Errorf("workflow %q: trigger.github_issues.exclude_repositories[%d] invalid format %q (expected owner/repo or owner/*)", workflowName, i, repo)
		}
	}
	if trigger.AgentStatusError != "" && strings.TrimSpace(trigger.AgentStatusError) == "" {
		return fmt.Errorf("workflow %q: trigger.github_issues.agent_status_error cannot be blank", workflowName)
	}
	if err := validateLabelList("workflow", workflowName, "trigger.github_issues.exclude_labels", trigger.ExcludeLabels); err != nil {
		return err
	}
	return nil
}

func validateLinearWorkflowTrigger(workflowName string, trigger *LinearWorkflowTrigger) error {
	if trigger.Event == "" {
		return fmt.Errorf("workflow %q: trigger.linear.event is required", workflowName)
	}
	switch trigger.Event {
	case "status", "status_changed", "issue_status_changed":
	default:
		return fmt.Errorf("workflow %q: invalid trigger.linear.event %q", workflowName, trigger.Event)
	}
	if len(trigger.States) == 0 {
		return fmt.Errorf("workflow %q: trigger.linear.states must include at least one status", workflowName)
	}
	for i, state := range trigger.States {
		if strings.TrimSpace(state) == "" {
			return fmt.Errorf("workflow %q: trigger.linear.states[%d] cannot be empty", workflowName, i)
		}
	}
	for i, project := range trigger.Projects {
		if strings.TrimSpace(project) == "" {
			return fmt.Errorf("workflow %q: trigger.linear.projects[%d] cannot be blank", workflowName, i)
		}
	}
	if trigger.AgentStatusError != "" && strings.TrimSpace(trigger.AgentStatusError) == "" {
		return fmt.Errorf("workflow %q: trigger.linear.agent_status_error cannot be blank", workflowName)
	}
	if err := validateLabelList("workflow", workflowName, "trigger.linear.exclude_labels", trigger.ExcludeLabels); err != nil {
		return err
	}
	return nil
}

func validateShortcutWorkflowTrigger(workflowName string, trigger *ShortcutWorkflowTrigger) error {
	if trigger.Event == "" {
		return fmt.Errorf("workflow %q: trigger.shortcut.event is required", workflowName)
	}
	switch trigger.Event {
	case "status", "status_changed", "story_status_changed":
	default:
		return fmt.Errorf("workflow %q: invalid trigger.shortcut.event %q", workflowName, trigger.Event)
	}
	if len(trigger.States) == 0 {
		return fmt.Errorf("workflow %q: trigger.shortcut.states must include at least one status", workflowName)
	}
	for i, state := range trigger.States {
		if strings.TrimSpace(state) == "" {
			return fmt.Errorf("workflow %q: trigger.shortcut.states[%d] cannot be empty", workflowName, i)
		}
	}
	if err := validateLabelList("workflow", workflowName, "trigger.shortcut.exclude_labels", trigger.ExcludeLabels); err != nil {
		return err
	}
	return nil
}

func validateLabelList(entityType, entityName, field string, labels []string) error {
	for i, label := range labels {
		if strings.TrimSpace(label) == "" {
			return fmt.Errorf("%s %q: %s[%d] cannot be blank", entityType, entityName, field, i)
		}
	}
	return nil
}

func validateJiraWorkflowTrigger(workflowName string, trigger *JiraWorkflowTrigger) error {
	if trigger.Event == "" {
		return fmt.Errorf("workflow %q: trigger.jira.event is required", workflowName)
	}
	switch trigger.Event {
	case "status", "status_changed", "issue_status_changed", "issue_created", "issue_updated":
	default:
		return fmt.Errorf("workflow %q: invalid trigger.jira.event %q", workflowName, trigger.Event)
	}
	if len(trigger.States) == 0 {
		return fmt.Errorf("workflow %q: trigger.jira.states must include at least one status", workflowName)
	}
	for i, state := range trigger.States {
		if strings.TrimSpace(state) == "" {
			return fmt.Errorf("workflow %q: trigger.jira.states[%d] cannot be empty", workflowName, i)
		}
	}
	for i, project := range trigger.Projects {
		if strings.TrimSpace(project) == "" {
			return fmt.Errorf("workflow %q: trigger.jira.projects[%d] cannot be empty", workflowName, i)
		}
	}
	if trigger.AgentStatusError != "" && strings.TrimSpace(trigger.AgentStatusError) == "" {
		return fmt.Errorf("workflow %q: trigger.jira.agent_status_error cannot be blank", workflowName)
	}
	return nil
}

func validRepoSelector(repo string) bool {
	return repoRegex.MatchString(repo) || repoWildcardRegex.MatchString(repo)
}

func validateFactoryInput(factoryName string, index int, input FactoryInput) error {
	if strings.TrimSpace(input.Name) == "" {
		return fmt.Errorf("factory %q: inputs[%d] name is required", factoryName, index)
	}

	if input.Type == "" {
		return fmt.Errorf("factory %q: inputs[%d] type is required", factoryName, index)
	}

	if !validFactoryInputTypes[input.Type] {
		return fmt.Errorf("factory %q: inputs[%d] invalid type %q (must be one of: string, number, bool, enum)", factoryName, index, input.Type)
	}

	// Validate enum has options
	if input.Type == "enum" && len(input.Options) == 0 {
		return fmt.Errorf("factory %q: inputs[%d] enum type requires options", factoryName, index)
	}

	// Validate regex pattern if provided
	if input.Validation != "" {
		if _, err := regexp.Compile(input.Validation); err != nil {
			return fmt.Errorf("factory %q: inputs[%d] invalid validation regex: %w", factoryName, index, err)
		}
	}

	// Validate min/max for numbers
	if input.Type == "number" {
		if input.Min != nil && input.Max != nil && *input.Min > *input.Max {
			return fmt.Errorf("factory %q: inputs[%d] min cannot be greater than max", factoryName, index)
		}
	}

	return nil
}

func validateGitHubTrigger(factoryName string, trigger *GitHubTrigger) error {
	if trigger.On == "" {
		return fmt.Errorf("factory %q: trigger.on is required", factoryName)
	}
	if !validGitHubTriggerTypes[trigger.On] {
		return fmt.Errorf("factory %q: invalid trigger.on %q (must be pull_request or issue)", factoryName, trigger.On)
	}

	if trigger.Action == "" {
		return fmt.Errorf("factory %q: trigger.action is required", factoryName)
	}
	if !validGitHubTriggerActions[trigger.Action] {
		return fmt.Errorf("factory %q: invalid trigger.action %q (must be one of: opened, synchronize, reopened, closed)", factoryName, trigger.Action)
	}

	return nil
}

func validateExternalTrigger(factoryName string, trigger *ExternalTrigger) error {
	if trigger.Source == "" {
		return fmt.Errorf("factory %q: external_trigger.source is required", factoryName)
	}
	if !validExternalTriggerSources[trigger.Source] {
		return fmt.Errorf("factory %q: invalid external_trigger.source %q (must be one of: github-release, generic-webhook)", factoryName, trigger.Source)
	}

	// Validate filter if provided
	if trigger.Filter != nil {
		if trigger.Filter.Repository != "" && !repoRegex.MatchString(trigger.Filter.Repository) {
			return fmt.Errorf("factory %q: invalid external_trigger.filter.repository %q (expected owner/repo)", factoryName, trigger.Filter.Repository)
		}
		if trigger.Filter.TagPattern != "" {
			// Simple validation: tag pattern should be non-empty and contain valid characters
			if strings.ContainsAny(trigger.Filter.TagPattern, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f") {
				return fmt.Errorf("factory %q: invalid external_trigger.filter.tag_pattern (contains control characters)", factoryName)
			}
		}
	}

	return nil
}

func validateRepositoryAccessList(field string, repos []GitHubRepoAccess, allowPatterns bool) error {
	for i, repo := range repos {
		if repo.Repo == "" {
			return fmt.Errorf("%s[%d]: repo is required", field, i)
		}
		if !allowPatterns && !repoRegex.MatchString(repo.Repo) {
			return fmt.Errorf("%s[%d]: invalid repo format %q (expected owner/repo)", field, i, repo.Repo)
		}
		if allowPatterns && !validRepositoryAccessSelector(repo.Repo) {
			return fmt.Errorf("%s[%d]: invalid repo format or pattern %q (expected owner/repo or a glob such as *, *-infra-*, or owner/*)", field, i, repo.Repo)
		}
		if repo.Permissions != "" && repo.Permissions != "read" && repo.Permissions != "write" {
			return fmt.Errorf("%s[%d]: invalid permissions %q (must be read or write)", field, i, repo.Permissions)
		}
	}
	return nil
}

func validRepositoryAccessSelector(selector string) bool {
	if selector == "" || strings.TrimSpace(selector) != selector || strings.Count(selector, "/") > 1 {
		return false
	}

	hasGlob := strings.ContainsAny(selector, "*?[")
	if !hasGlob {
		return repoRegex.MatchString(selector)
	}
	if _, err := path.Match(selector, ""); err != nil {
		return false
	}

	parts := strings.Split(selector, "/")
	if len(parts) == 2 && (parts[0] == "" || parts[1] == "") {
		return false
	}
	for _, r := range selector {
		if r == '/' || r == '*' || r == '?' || r == '[' || r == ']' ||
			r == '-' || r == '_' || r == '.' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

// Validate validates a TemplateConfig and returns an error if invalid.
func (t *TemplateConfig) Validate() error {
	if t == nil {
		return fmt.Errorf("template config is nil")
	}

	// Provider is required
	if t.Provider == "" {
		return fmt.Errorf("template provider is required")
	}
	if !validProviders[t.Provider] {
		return fmt.Errorf("invalid provider %q (must be one of: %s)", t.Provider, validProviderList)
	}

	// Validate color if provided
	if t.Color != "" && !validColors[t.Color] {
		return fmt.Errorf("invalid color %q", t.Color)
	}

	if err := validateRepositoryAccessList("repositories", t.Repositories, false); err != nil {
		return err
	}

	// Validate GitHub repos if provided
	if t.GitHub != nil {
		if err := validateRepositoryAccessList("github.repos", t.GitHub.Repos, false); err != nil {
			return err
		}
	}

	// Validate MCPs if provided
	for i, mcp := range t.MCPs {
		if strings.TrimSpace(mcp.Name) == "" {
			return fmt.Errorf("mcps[%d]: name is required", i)
		}
	}

	// Validate secrets (legacy) if provided
	for i, secret := range t.Secrets {
		if err := validateSecretRef("secrets["+fmt.Sprintf("%d", i)+"]", secret); err != nil {
			return err
		}
	}

	return nil
}

func validateSecretRef(path string, secret SecretRef) error {
	if secret.Type == "" {
		return fmt.Errorf("%s: type is required", path)
	}

	validTypes := map[string]bool{"linear": true, "shortcut": true, "github": true, "github-issues": true, "jira": true, "custom": true}
	if !validTypes[secret.Type] {
		return fmt.Errorf("%s: invalid type %q (must be one of: linear, shortcut, github, github-issues, jira, custom)", path, secret.Type)
	}

	if secret.Type == "custom" && secret.Name == "" {
		return fmt.Errorf("%s: name is required for custom type", path)
	}

	return nil
}

// ValidateMCPServerConfig validates an MCPServerHubConfig
func ValidateMCPServerConfig(mcp *MCPServerHubConfig) error {
	if mcp == nil {
		return fmt.Errorf("MCP server config is nil")
	}

	if strings.TrimSpace(mcp.Name) == "" {
		return fmt.Errorf("MCP server name is required")
	}

	if mcp.Source == "" {
		return fmt.Errorf("MCP server %q: source is required", mcp.Name)
	}

	if !validMCPSources[string(mcp.Source)] {
		return fmt.Errorf("MCP server %q: invalid source %q (must be one of: npx, uvx, smithery, docker, sse)", mcp.Name, mcp.Source)
	}

	// Validate required fields based on source
	switch mcp.Source {
	case MCPSourceNpx, MCPSourceUvx, MCPSourceSmithery:
		if mcp.Package == "" {
			return fmt.Errorf("MCP server %q: package is required for %s source", mcp.Name, mcp.Source)
		}
	case MCPSourceDocker:
		if mcp.Image == "" {
			return fmt.Errorf("MCP server %q: image is required for docker source", mcp.Name)
		}
	case MCPSourceSSE:
		if mcp.URL == "" {
			return fmt.Errorf("MCP server %q: url is required for sse source", mcp.Name)
		}
	}

	return nil
}

// ValidateProviderConfig validates a ProviderConfig
func ValidateProviderConfig(name string, cfg *ProviderConfig) error {
	if cfg == nil {
		return fmt.Errorf("provider %q: config is nil", name)
	}

	// Type is required. If name is provided but type is empty, use name as type.
	providerType := cfg.Type
	if providerType == "" && name != "" {
		providerType = name
	}

	if providerType == "" {
		return fmt.Errorf("provider type is required")
	}

	if !validProviders[providerType] {
		return fmt.Errorf("invalid provider type %q (must be one of: %s)", providerType, validProviderList)
	}

	return nil
}

// ValidateNotificationsConfig validates the structural invariants of a
// NotificationsConfig: notifier entries are named and typed, the scheduled
// block is well-formed, and the lifecycle block references a defined notifier.
// Provider-level checks (supported type, secret resolution, provider settings)
// happen in the hub, which owns the provider registry and the secrets.
// A nil config is valid (feature absent).
func ValidateNotificationsConfig(cfg *NotificationsConfig) error {
	if cfg == nil {
		return nil
	}
	if err := validateNotifiersBlock(cfg); err != nil {
		return err
	}
	if err := validateScheduledBlock(cfg); err != nil {
		return err
	}
	if err := validateLifecycleBlock(cfg); err != nil {
		return err
	}
	return validateInfraBlock(cfg)
}

// ValidateScheduledNotificationsConfig validates only what the scheduled
// notifier tick consumes: the notifier map and the scheduled block. Each
// minute tick gates on the validity of its own feature's config, so a defect
// in the lifecycle block — say, an idle_after typo in a DISABLED block, which
// the lifecycle tick itself tolerates by returning before it validates — must
// not pause every scheduled report, and vice versa.
// ValidateNotificationsConfig composes both for the paths that judge the
// whole block (the settings PATCH, hub.yaml validation, the doctor).
func ValidateScheduledNotificationsConfig(cfg *NotificationsConfig) error {
	if cfg == nil {
		return nil
	}
	if err := validateNotifiersBlock(cfg); err != nil {
		return err
	}
	return validateScheduledBlock(cfg)
}

// ValidateLifecycleNotificationsConfig validates only what the lifecycle
// notifier tick consumes: the notifier map and the lifecycle block. See
// ValidateScheduledNotificationsConfig for why the two features gate
// separately.
func ValidateLifecycleNotificationsConfig(cfg *NotificationsConfig) error {
	if cfg == nil {
		return nil
	}
	if err := validateNotifiersBlock(cfg); err != nil {
		return err
	}
	return validateLifecycleBlock(cfg)
}

// ValidateInfraNotificationsConfig validates only the config consumed by the
// infrastructure notifier, so an unrelated scheduled or lifecycle typo never
// silences an outage alert.
func ValidateInfraNotificationsConfig(cfg *NotificationsConfig) error {
	if cfg == nil {
		return nil
	}
	if err := validateNotifiersBlock(cfg); err != nil {
		return err
	}
	return validateInfraBlock(cfg)
}

func validateNotifiersBlock(cfg *NotificationsConfig) error {
	for name, notifier := range cfg.Notifiers {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("notifications.notifiers: notifier name is required")
		}
		// TrimSpace does not strip NUL or other control characters, and both
		// the settings PATCH and hub.yaml round-trip them. The hub keys its
		// per-route delivery state by notifier name and reserves a NUL-prefixed
		// sentinel for the legacy (un-routed) rows, so a name carrying one
		// collides with it and fences an event for every other route; a name
		// carrying a newline forges hub log lines.
		if strings.ContainsFunc(name, unicode.IsControl) {
			return fmt.Errorf("notifications.notifiers: notifier name %q cannot contain control characters", name)
		}
		if strings.TrimSpace(notifier.Type) == "" {
			return fmt.Errorf("notifications.notifiers.%s: type is required", name)
		}
	}
	return nil
}

func validateScheduledBlock(cfg *NotificationsConfig) error {
	seenScheduled := make(map[string]struct{}, len(cfg.Scheduled))
	for i, scheduled := range cfg.Scheduled {
		if err := ValidateScheduledNotification(cfg, i); err != nil {
			return err
		}
		if _, duplicate := seenScheduled[scheduled.ID]; duplicate {
			return fmt.Errorf("notifications.scheduled[%d]: id %q is duplicated", i, scheduled.ID)
		}
		seenScheduled[scheduled.ID] = struct{}{}
	}
	return nil
}

// ValidateScheduledNotification validates one scheduled entry's own fields
// against cfg's notifier map — everything except the cross-entry duplicate-id
// check, which needs the whole list. Exported so the settings PATCH handler
// can validate only the entries a patch adds or edits, exempting stored ones
// it merely re-sends.
func ValidateScheduledNotification(cfg *NotificationsConfig, i int) error {
	scheduled := cfg.Scheduled[i]
	prefix := fmt.Sprintf("notifications.scheduled[%d]", i)
	if strings.TrimSpace(scheduled.ID) == "" {
		return fmt.Errorf("%s: id is required", prefix)
	}
	// Same ban as notifier names: the hub keys each destination's
	// dedupe row by the schedule id and via joined with a NUL sentinel,
	// so an id (or a not-yet-checked via on a disabled schedule) carrying
	// control characters could collide with another pair's row or forge
	// hub log lines.
	if strings.ContainsFunc(scheduled.ID, unicode.IsControl) {
		return fmt.Errorf("%s: id %q cannot contain control characters", prefix, scheduled.ID)
	}
	if strings.TrimSpace(scheduled.Report) == "" {
		return fmt.Errorf("%s: report is required", prefix)
	}
	if len(scheduled.Via) == 0 {
		return fmt.Errorf("%s: via is required", prefix)
	}
	scheduledEnabled := scheduled.Enabled == nil || *scheduled.Enabled
	seenVia := make(map[string]struct{}, len(scheduled.Via))
	for _, via := range scheduled.Via {
		// The scheduler resolves and keys state by the TrimSpace'd via —
		// matching the lifecycle routes — so dedupe and the
		// notifier lookup run on the trimmed name too.
		trimmedVia := strings.TrimSpace(via)
		// A via that trims to nothing can never name a notifier and would key
		// the schedule's state rows by an empty via segment; rejected even on
		// a disabled schedule — like the control-character ban below — so a
		// pause-then-re-enable cannot round-trip one into a confusing
		// "does not name a configured notifier" error later.
		if trimmedVia == "" {
			return fmt.Errorf("%s: via entries cannot be blank", prefix)
		}
		// The scheduler sends once per pending via entry, so a repeated
		// name would post the same report twice in the same tick — exactly
		// as a repeated lifecycle route would, and rejected the same way.
		if _, duplicate := seenVia[trimmedVia]; duplicate {
			return fmt.Errorf("%s: via %q is duplicated", prefix, via)
		}
		seenVia[trimmedVia] = struct{}{}
		// An enabled schedule's via must name a notifier (whose name is
		// already control-character-free); a disabled one skips that
		// check, so ban control characters here too — a paused schedule
		// still writes state rows keyed by its via.
		if strings.ContainsFunc(via, unicode.IsControl) {
			return fmt.Errorf("%s: via %q cannot contain control characters", prefix, via)
		}
		// The notifier reference is checked only while the schedule is
		// enabled, symmetrically with the disabled lifecycle block:
		// an operator who pauses a schedule and then deletes its notifier
		// must not be left with a hub that refuses to load, or a settings
		// screen whose every save 400s on an entry it renders with a
		// "no longer configured" warning instead.
		if !scheduledEnabled {
			continue
		}
		if _, ok := cfg.Notifiers[trimmedVia]; !ok {
			return fmt.Errorf("%s: via %q does not name a configured notifier (defined: %s)", prefix, via, notifierNames(cfg.Notifiers))
		}
	}
	if _, err := time.Parse("15:04", scheduled.At); err != nil {
		return fmt.Errorf("%s: invalid at %q: %w", prefix, scheduled.At, err)
	}
	if scheduled.Timezone != "" {
		if _, err := time.LoadLocation(scheduled.Timezone); err != nil {
			return fmt.Errorf("%s: invalid timezone %q: %w", prefix, scheduled.Timezone, err)
		}
	}
	validWeekdays := map[string]struct{}{"mon": {}, "tue": {}, "wed": {}, "thu": {}, "fri": {}, "sat": {}, "sun": {}}
	seenWeekdays := make(map[string]struct{}, len(scheduled.Weekdays))
	for _, weekday := range scheduled.Weekdays {
		if _, ok := validWeekdays[weekday]; !ok {
			return fmt.Errorf("%s: weekday %q is invalid", prefix, weekday)
		}
		if _, duplicate := seenWeekdays[weekday]; duplicate {
			return fmt.Errorf("%s: weekday %q is duplicated", prefix, weekday)
		}
		seenWeekdays[weekday] = struct{}{}
	}
	return nil
}

func validateLifecycleBlock(cfg *NotificationsConfig) error {
	lc := cfg.Lifecycle
	if lc == nil {
		return nil
	}
	if lc.Via != "" && len(lc.Routes) != 0 {
		return fmt.Errorf("notifications.lifecycle: via and routes cannot both be set")
	}
	// The poll interval is validated even when lifecycle is disabled, so a
	// typo is caught before the operator flips the feature on.
	if lc.PollInterval != "" {
		d, err := time.ParseDuration(lc.PollInterval)
		if err != nil {
			return fmt.Errorf("notifications.lifecycle: invalid poll_interval %q: %w", lc.PollInterval, err)
		}
		if d < time.Second {
			return fmt.Errorf("notifications.lifecycle: poll_interval must be at least 1s, got %q", lc.PollInterval)
		}
	}
	// idle_after gets the same always-on validation: a typo must be caught
	// before the operator flips the feature on. The 1m floor keeps the idle
	// alert meaningful — the detector ticks every 2 minutes, so sub-minute
	// thresholds cannot be honoured and would only promise noise.
	if lc.IdleAfter != "" {
		d, err := time.ParseDuration(lc.IdleAfter)
		if err != nil {
			return fmt.Errorf("notifications.lifecycle: invalid idle_after %q: %w", lc.IdleAfter, err)
		}
		if d < time.Minute {
			return fmt.Errorf("notifications.lifecycle: idle_after must be at least 1m, got %q", lc.IdleAfter)
		}
	}
	if lc.StageProgressAfter != "" {
		d, err := time.ParseDuration(lc.StageProgressAfter)
		if err != nil {
			return fmt.Errorf("notifications.lifecycle: invalid stage_progress_after %q: %w", lc.StageProgressAfter, err)
		}
		if d < time.Minute {
			return fmt.Errorf("notifications.lifecycle: stage_progress_after must be at least 1m, got %q", lc.StageProgressAfter)
		}
	}
	if !lc.IsEnabled() {
		return nil
	}
	// Routes are validated only from here on, symmetrically with the legacy
	// `via` below: a DISABLED lifecycle block with a dangling reference is
	// accepted (an operator who mutes alerts and then deletes the notifier
	// must not be left with a hub that refuses to load), and the settings
	// screen derives its route list from that same `via`. Validating routes
	// above the short-circuit made every save from that screen 400 on a route
	// entry it never renders, with no way to drop it from the UI.
	seenRoutes := make(map[string]struct{}, len(lc.Routes))
	for i, route := range lc.Routes {
		via := strings.TrimSpace(route.Via)
		if via == "" {
			return fmt.Errorf("notifications.lifecycle.routes[%d]: via is required (the name of a notifier under notifications.notifiers)", i)
		}
		if _, ok := cfg.Notifiers[via]; !ok {
			return fmt.Errorf("notifications.lifecycle.routes[%d]: via %q does not name a configured notifier (defined: %s)", i, via, notifierNames(cfg.Notifiers))
		}
		if _, duplicate := seenRoutes[via]; duplicate {
			return fmt.Errorf("notifications.lifecycle.routes[%d]: via %q is duplicated", i, via)
		}
		seenRoutes[via] = struct{}{}

		seenEvents := make(map[string]struct{}, len(route.Events))
		for _, event := range route.Events {
			if !IsLifecycleEventType(event) {
				return fmt.Errorf("notifications.lifecycle.routes[%d]: event %q is not a supported lifecycle event type", i, event)
			}
			if _, duplicate := seenEvents[event]; duplicate {
				return fmt.Errorf("notifications.lifecycle.routes[%d]: event %q is duplicated", i, event)
			}
			seenEvents[event] = struct{}{}
		}
	}
	if len(lc.EffectiveRoutes()) == 0 {
		return fmt.Errorf("notifications.lifecycle: via is required when enabled (the name of a notifier under notifications.notifiers)")
	}
	if lc.Via == "" {
		return nil
	}
	via := strings.TrimSpace(lc.Via)
	if _, ok := cfg.Notifiers[via]; !ok {
		return fmt.Errorf("notifications.lifecycle: via %q does not name a configured notifier (defined: %s)", via, notifierNames(cfg.Notifiers))
	}
	return nil
}

func validateInfraBlock(cfg *NotificationsConfig) error {
	ic := cfg.Infra
	if ic == nil {
		return nil
	}
	for _, field := range []struct{ name, value string }{{"poll_interval", ic.PollInterval}, {"repeat_after", ic.RepeatAfter}} {
		if field.value == "" {
			continue
		}
		if _, err := time.ParseDuration(field.value); err != nil {
			return fmt.Errorf("notifications.infra: invalid %s %q: %w", field.name, field.value, err)
		}
	}
	if !ic.IsEnabled() {
		return nil
	}
	if len(ic.Routes) == 0 {
		return fmt.Errorf("notifications.infra: routes are required when enabled")
	}
	seenRoutes := map[string]struct{}{}
	for i, route := range ic.Routes {
		via := strings.TrimSpace(route.Via)
		if via == "" {
			return fmt.Errorf("notifications.infra.routes[%d]: via is required (the name of a notifier under notifications.notifiers)", i)
		}
		if _, ok := cfg.Notifiers[via]; !ok {
			return fmt.Errorf("notifications.infra.routes[%d]: via %q does not name a configured notifier (defined: %s)", i, via, notifierNames(cfg.Notifiers))
		}
		if _, ok := seenRoutes[via]; ok {
			return fmt.Errorf("notifications.infra.routes[%d]: via %q is duplicated", i, via)
		}
		seenRoutes[via] = struct{}{}
		seenEvents := map[string]struct{}{}
		for _, event := range route.Events {
			if !IsInfraEventType(event) {
				return fmt.Errorf("notifications.infra.routes[%d]: event %q is not a supported infrastructure event type", i, event)
			}
			if _, ok := seenEvents[event]; ok {
				return fmt.Errorf("notifications.infra.routes[%d]: event %q is duplicated", i, event)
			}
			seenEvents[event] = struct{}{}
		}
	}
	return nil
}

func notifierNames(notifiers map[string]NotifierConfig) string {
	if len(notifiers) == 0 {
		return "none"
	}
	names := make([]string, 0, len(notifiers))
	for name := range notifiers {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// ValidateHubConfig performs basic validation on HubConfig
func (h *HubConfig) Validate() error {
	if h == nil {
		return fmt.Errorf("hub config is nil")
	}

	// Validate factories
	for i, factory := range h.Factories {
		if err := factory.Validate(); err != nil {
			return fmt.Errorf("factories[%d]: %w", i, err)
		}
	}

	// Validate MCP servers
	for i, mcp := range h.MCPServers {
		if err := ValidateMCPServerConfig(mcp); err != nil {
			return fmt.Errorf("mcp_servers[%d]: %w", i, err)
		}
	}

	// Validate providers
	for name, provider := range h.Providers {
		if err := ValidateProviderConfig(name, &provider); err != nil {
			return err
		}
	}

	// Validate notifications
	if err := ValidateNotificationsConfig(h.Notifications); err != nil {
		return err
	}

	return nil
}
