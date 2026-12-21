package types

import (
	"strings"
	"testing"
)

func TestParseStageModel(t *testing.T) {
	maxModel := "a" + strings.Repeat("b", 127)

	valid := []struct {
		raw      string
		provider string
	}{
		{"anthropic/claude-sonnet-4-6", "anthropic"},
		{"openai/gpt-5.5", "openai"},
		{"fireworks/accounts/fireworks/models/x", "fireworks"},
		{"ollama/qwen2.5-coder:1.5b", "ollama"},
		{"grok/grok-4", "grok"},
		{"openai/" + maxModel, "openai"},
	}
	for _, tc := range valid {
		t.Run("valid "+tc.raw, func(t *testing.T) {
			provider, err := ParseStageModel(tc.raw)
			if err != nil {
				t.Fatalf("ParseStageModel(%q) error = %v", tc.raw, err)
			}
			if provider != tc.provider {
				t.Fatalf("ParseStageModel(%q) provider = %q, want %q", tc.raw, provider, tc.provider)
			}
		})
	}

	malformed := []string{
		"claude",
		"anthropic/",
		"/gpt-5.5",
		"Anthropic/x",
		"anthropic/ x",
		"openai/gpt-5.5@work",
		"openai/-x",
		"openai/gpt$(id)",
		"openai/a'b",
		`openai/a"b`,
		"openai/a\nb",
		"openai/" + maxModel + "c",
	}
	for _, raw := range malformed {
		t.Run("malformed "+raw, func(t *testing.T) {
			provider, err := ParseStageModel(raw)
			if err == nil {
				t.Fatalf("ParseStageModel(%q) = %q, want error", raw, provider)
			}
			if provider != "" {
				t.Fatalf("ParseStageModel(%q) provider = %q on error, want empty", raw, provider)
			}
			msg := err.Error()
			if !strings.Contains(msg, `must be "<provider>/<model>"`) {
				t.Fatalf("ParseStageModel(%q) error = %q, want format error", raw, msg)
			}
			if strings.ContainsAny(msg, "\n\r") {
				t.Fatalf("ParseStageModel(%q) error contains a raw line break: %q", raw, msg)
			}
		})
	}

	t.Run("newline is quoted with %q", func(t *testing.T) {
		_, err := ParseStageModel("openai/a\nb")
		if err == nil || !strings.Contains(err.Error(), `"openai/a\nb"`) {
			t.Fatalf("error = %v, want the value quoted as \"openai/a\\nb\"", err)
		}
	})

	exact := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "", "model must not be empty"},
		{"whitespace only", " \t\n ", "model must not be empty"},
		{"codex", "codex/gpt-5.5", "codex/* is a CLI runtime and not supported as a stage model"},
		{"unknown provider", "groq/llama", `unknown provider "groq"`},
		{"leading space", " openai/gpt-5.5", `model " openai/gpt-5.5" must not have leading or trailing whitespace`},
		{"trailing space", "openai/gpt-5.5 ", `model "openai/gpt-5.5 " must not have leading or trailing whitespace`},
		{"surrounding whitespace", "  openai/gpt-5.5\t\n", `model "  openai/gpt-5.5\t\n" must not have leading or trailing whitespace`},
	}
	for _, tc := range exact {
		t.Run(tc.name, func(t *testing.T) {
			provider, err := ParseStageModel(tc.raw)
			if err == nil {
				t.Fatalf("ParseStageModel(%q) = %q, want error %q", tc.raw, provider, tc.want)
			}
			if err.Error() != tc.want {
				t.Fatalf("ParseStageModel(%q) error = %q, want %q", tc.raw, err.Error(), tc.want)
			}
		})
	}
}

func TestPipelineStageModels(t *testing.T) {
	refs, err := PipelineStageModels(`
initial_plan: false
stages:
  - id: plan
    entry: true
    model: anthropic/claude-sonnet-4-6
    gate:
      output: plan
    on_enter:
      inject: write a plan
  - id: implement
    on_enter:
      judge:
        model: codex/gpt-5.5
        inputs: [git_diff]
  - id: review
    model: ""
  - id: done
    terminal: true
    model: openai/gpt-5.5
`)
	if err != nil {
		t.Fatalf("PipelineStageModels: %v", err)
	}
	want := []StageModelRef{
		{StageID: "plan", Model: "anthropic/claude-sonnet-4-6", Present: true},
		{StageID: "implement"},
		{StageID: "review", Model: "", Present: true},
		{StageID: "done", Model: "openai/gpt-5.5", Present: true, Terminal: true},
	}
	if len(refs) != len(want) {
		t.Fatalf("refs = %+v, want %+v", refs, want)
	}
	for i := range want {
		if refs[i] != want[i] {
			t.Fatalf("refs[%d] = %+v, want %+v", i, refs[i], want[i])
		}
	}

	if _, err := PipelineStageModels("stages: [\n  - id: x\n"); err == nil {
		t.Fatal("malformed YAML: want error")
	}
}
