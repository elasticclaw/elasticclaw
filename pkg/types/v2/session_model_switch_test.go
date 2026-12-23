package v2_test

import (
	"strings"
	"testing"

	v2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
)

// T-B4.1: session.model_switch is scheduled by the runtime from
// states.<state>.model; a workflow that authors it is rejected wherever
// effects can be written, with the offending effect's path in the error.
func TestValidateWorkflowRejectsAuthoredSessionModelSwitch(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		path string
	}{
		"on_enter": {
			yaml: `
schema_version: 2
name: authored-switch-on-enter
initial_state: s
states:
  s:
    model: openai/gpt-5.5
    on_enter:
      effects:
        - agent.task:
            prompt: Work.
        - session.model_switch:
            model: anthropic/claude-haiku-4-5
  done: {terminal: true}
transitions:
  finish:
    from: s
    on: agent.task.completed
    to: done
`,
			path: "states.s.on_enter.effects[1].session.model_switch",
		},
		"transition": {
			yaml: `
schema_version: 2
name: authored-switch-transition
initial_state: s
states:
  s: {}
  review: {}
  done: {terminal: true}
transitions:
  to_review:
    from: s
    on: agent.task.completed
    to: review
    effects:
      - session.model_switch:
          model: openai/gpt-5.5
  finish:
    from: review
    on: agent.task.completed
    to: done
`,
			path: "transitions.to_review.effects[0].session.model_switch",
		},
		"event_clause": {
			yaml: `
schema_version: 2
name: authored-switch-event
initial_state: s
states:
  s: {}
  done: {terminal: true}
transitions:
  finish:
    from: s
    on: agent.task.completed
    to: done
events:
  ci.run.completed:
    clauses:
      - from: s
        effects:
          - session.model_switch: {}
`,
			path: "events.ci.run.completed.clauses[0].effects[0].session.model_switch",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := v2.ParseAndValidateWorkflow([]byte(tc.yaml))
			if err == nil {
				t.Fatal("authored session.model_switch effect was accepted")
			}
			if !strings.Contains(err.Error(), tc.path) || !strings.Contains(err.Error(), "cannot be authored") {
				t.Fatalf("error = %v, want path %q and an authoring rejection", err, tc.path)
			}
		})
	}
}

// The runtime switch needs no connection capability, so a workflow's
// required capabilities never grow because of it.
func TestCapabilityForEffectExcludesSessionModelSwitch(t *testing.T) {
	if capability, ok := v2.CapabilityForEffect(v2.EffectSessionModelSwitch); ok {
		t.Fatalf("CapabilityForEffect(%q) = %q, true; want no capability", v2.EffectSessionModelSwitch, capability)
	}
}
