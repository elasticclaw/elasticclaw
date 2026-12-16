package types

import (
	"strings"
	"testing"
)

func TestPipelineStageModelsTreatsNullModelAsPresentEmpty(t *testing.T) {
	for name, model := range map[string]string{"bare key": "model:", "null": "model: null", "tilde": "model: ~"} {
		t.Run(name, func(t *testing.T) {
			refs, err := PipelineStageModels("stages:\n  - id: a\n    " + model + "\n  - id: b\n")
			if err != nil {
				t.Fatal(err)
			}
			if len(refs) != 2 || !refs[0].Present || refs[0].Model != "" || refs[1].Present {
				t.Fatalf("refs = %+v, want first present-empty and second absent", refs)
			}
		})
	}
}

func TestWorkflowConfigValidateUsesRawConfigForStageModels(t *testing.T) {
	cases := map[string]string{
		"null model":     "stages:\n  - id: a\n    entry: true\n    model:\n  - id: done\n    terminal: true\n",
		"codex model":    "stages:\n  - id: a\n    entry: true\n    model: codex/x\n  - id: done\n    terminal: true\n",
		"terminal model": "stages:\n  - id: a\n    entry: true\n  - id: done\n    terminal: true\n    model: openai/gpt-5.5\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			// Only the raw document carries the stages, like an API client that
			// posts rawConfig without typed stages.
			w := &WorkflowConfig{Name: "wf", RawConfig: raw}
			err := validateWorkflowStageModels(w)
			if err == nil || !strings.Contains(err.Error(), `workflow "wf"`) {
				t.Fatalf("validateWorkflowStageModels(%s) = %v, want a stage model error", name, err)
			}
		})
	}
	// A raw document that does not parse must fail instead of skipping the
	// stage model rules.
	for name, raw := range map[string]string{
		"syntax error":    "stages:\n  - id: a\n    model: [codex/x\n",
		"stages not list": "stages:\n  id: a\n  model: codex/x\n",
	} {
		w := &WorkflowConfig{Name: "wf", RawConfig: raw}
		if err := validateWorkflowStageModels(w); err == nil || !strings.Contains(err.Error(), `workflow "wf": raw config`) {
			t.Fatalf("validateWorkflowStageModels(%s) = %v, want a raw config error", name, err)
		}
	}
	valid := &WorkflowConfig{Name: "wf", RawConfig: "stages:\n  - id: a\n    entry: true\n    model: openai/gpt-5.5\n  - id: done\n    terminal: true\n"}
	if err := validateWorkflowStageModels(valid); err != nil {
		t.Fatalf("valid raw config rejected: %v", err)
	}
}
