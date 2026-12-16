package types

import (
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// StageModelProviders are the API-key providers accepted in a stage `model`.
var StageModelProviders = map[string]bool{"anthropic": true, "openai": true, "fireworks": true, "ollama": true, "grok": true}

// StageModelRef is the `model` of one workflow stage (v1) or state (v2).
type StageModelRef struct {
	StageID  string
	Model    string // raw value; meaningful only when Present
	Present  bool   // the key exists in the document, even if empty
	Terminal bool
}

var stageModelPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[A-Za-z0-9][A-Za-z0-9._:/+-]{0,127}$`)

// ParseStageModel validates a present `provider/model` stage model and returns its provider.
// Leading or trailing whitespace is rejected rather than trimmed, so the stored
// value is always the validated value.
// Callers apply the presence and terminal rules: a present model on a terminal
// stage is rejected even when empty.
func ParseStageModel(raw string) (provider string, err error) {
	value := raw
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("model must not be empty")
	}
	if value != strings.TrimSpace(value) {
		return "", fmt.Errorf("model %q must not have leading or trailing whitespace", value)
	}
	if !stageModelPattern.MatchString(value) {
		return "", fmt.Errorf("model %q must be \"<provider>/<model>\" (letters, digits and . _ : / + - only, at most 128 characters after the provider)", value)
	}
	provider, _, _ = strings.Cut(value, "/")
	if provider == "codex" {
		return "", fmt.Errorf("codex/* is a CLI runtime and not supported as a stage model")
	}
	if !StageModelProviders[provider] {
		return "", fmt.Errorf("unknown provider %q", provider)
	}
	return provider, nil
}

// PipelineStageModels reads id/terminal/model of every stage of a v1 pipeline YAML
// with a minimal struct. The model is read as a yaml.Node so a null value
// (`model:`) counts as present-but-empty instead of absent. It never calls pipeline.Parse (no import
// cycle, and it stays lenient about every other key).
func PipelineStageModels(pipelineYAML string) ([]StageModelRef, error) {
	var doc struct {
		Stages []struct {
			ID       string    `yaml:"id"`
			Terminal bool      `yaml:"terminal"`
			Model    yaml.Node `yaml:"model"` // Kind 0 = key absent; a null value (`model:`) is present but empty
		} `yaml:"stages"`
	}
	if err := yaml.Unmarshal([]byte(pipelineYAML), &doc); err != nil {
		return nil, fmt.Errorf("pipeline YAML: %w", err)
	}
	if len(doc.Stages) == 0 {
		return nil, nil
	}
	refs := make([]StageModelRef, len(doc.Stages))
	for i, stage := range doc.Stages {
		refs[i] = StageModelRef{StageID: stage.ID, Terminal: stage.Terminal, Present: stage.Model.Kind != 0}
		if stage.Model.Kind == yaml.ScalarNode && stage.Model.Tag != "!!null" {
			refs[i].Model = stage.Model.Value
		}
	}
	return refs, nil
}
