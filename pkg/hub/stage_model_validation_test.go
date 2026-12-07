package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

func pushStageModelTestRequest(t *testing.T, s *Server, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(data)))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

func TestWorkspaceWorkflowSaveRejectsInvalidStageModel(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("ELASTICCLAW_HUB_CONFIG", configDir+"/hub.yaml")
	s, _ := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")

	rr := pushStageModelTestRequest(t, s, "/api/workspaces", map[string]interface{}{
		"workspaces": []map[string]interface{}{{"name": "engineering", "repositories": []string{"elasticclaw/elasticclaw"}}},
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("workspace push status = %d, body = %s", rr.Code, rr.Body.String())
	}

	stagesWorkflow := func(name string, target map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{
			"name":                  name,
			"integration":           "github",
			"enable_manual_trigger": true,
			"stages": []map[string]interface{}{
				{"id": "plan", "entry": true},
				target,
				{"id": "done", "terminal": true},
			},
		}
	}

	invalid := []struct {
		name     string
		workflow map[string]interface{}
		stageID  string
		wantErr  string
	}{
		{
			name:     "codex model",
			workflow: stagesWorkflow("bad-codex", map[string]interface{}{"id": "work", "model": "codex/x"}),
			stageID:  "work",
			wantErr:  "codex/* is a CLI runtime",
		},
		{
			name:     "present empty model",
			workflow: stagesWorkflow("bad-empty", map[string]interface{}{"id": "work", "model": ""}),
			stageID:  "work",
			wantErr:  "model must not be empty",
		},
		{
			name:     "unknown provider",
			workflow: stagesWorkflow("bad-provider", map[string]interface{}{"id": "work", "model": "groq/llama"}),
			stageID:  "work",
			wantErr:  `unknown provider "groq"`,
		},
		{
			name:     "terminal stage model",
			workflow: stagesWorkflow("bad-terminal", map[string]interface{}{"id": "finish", "terminal": true, "model": "openai/gpt-5.5"}),
			stageID:  "finish",
			wantErr:  "model is not allowed on terminal stages",
		},
		{
			name: "pipeline yaml only",
			workflow: map[string]interface{}{
				"name":                  "bad-pipeline",
				"integration":           "github",
				"enable_manual_trigger": true,
				"pipelineYAML":          "stages:\n  - id: plan\n    entry: true\n  - id: review\n    model: haiku\n",
			},
			stageID: "review",
			wantErr: `must be "<provider>/<model>"`,
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			rr := pushStageModelTestRequest(t, s, "/api/workspaces/engineering/workflows", map[string]interface{}{
				"workflows": []map[string]interface{}{tc.workflow},
			})
			if rr.Code < 400 || rr.Code >= 500 {
				t.Fatalf("status = %d, want 4xx, body = %s", rr.Code, rr.Body.String())
			}
			body := rr.Body.String()
			for _, want := range []string{`"` + tc.stageID + `"`, tc.wantErr} {
				if !strings.Contains(body, want) {
					t.Fatalf("body = %q, want it to contain %q", body, want)
				}
			}
			name := tc.workflow["name"].(string)
			if _, _, ok, err := s.resolveWorkflowConfig("engineering", name); err != nil || ok {
				t.Fatalf("rejected workflow %q persisted (ok=%v, err=%v)", name, ok, err)
			}
		})
	}

	t.Run("valid models saved unchanged", func(t *testing.T) {
		rr := pushStageModelTestRequest(t, s, "/api/workspaces/engineering/workflows", map[string]interface{}{
			"workflows": []map[string]interface{}{{
				"name":                  "staged",
				"integration":           "github",
				"enable_manual_trigger": true,
				"stages": []map[string]interface{}{
					{"id": "plan", "entry": true, "model": "anthropic/claude-sonnet-4-6"},
					{"id": "work", "model": "openai/gpt-5.5"},
					{"id": "done", "terminal": true},
				},
			}},
		})
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
		}
		_, workflow, ok, err := s.resolveWorkflowConfig("engineering", "staged")
		if err != nil || !ok {
			t.Fatalf("resolve saved workflow: ok=%v err=%v", ok, err)
		}
		refs, err := types.PipelineStageModels(workflow.PipelineYAML)
		if err != nil {
			t.Fatalf("saved pipeline yaml: %v", err)
		}
		want := []types.StageModelRef{
			{StageID: "plan", Model: "anthropic/claude-sonnet-4-6", Present: true},
			{StageID: "work", Model: "openai/gpt-5.5", Present: true},
			{StageID: "done", Terminal: true},
		}
		if len(refs) != len(want) {
			t.Fatalf("saved stage models = %+v, want %+v", refs, want)
		}
		for i := range want {
			if refs[i] != want[i] {
				t.Fatalf("saved stage models[%d] = %+v, want %+v", i, refs[i], want[i])
			}
		}
	})
}

func TestSchemaV2ValidateRejectsInvalidStateModel(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("ELASTICCLAW_HUB_CONFIG", configDir+"/hub.yaml")

	if err := saveExternalWorkspace(&types.WorkspaceConfig{
		Name:  "engineering",
		Files: map[string]string{"elasticclaw-config.yaml": testWorkspaceV2YAML},
	}); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}

	const anchor = "  implementing:\n    phase: build\n"
	if !strings.Contains(testWorkflowV2YAML, anchor) {
		t.Fatalf("fixture anchor %q missing from testWorkflowV2YAML", anchor)
	}
	withModel := func(model string) string {
		return strings.Replace(testWorkflowV2YAML, anchor, anchor+"    model: "+model+"\n", 1)
	}

	for _, tc := range []struct {
		name    string
		model   string
		wantErr string
	}{
		{"codex", "codex/x", "codex/* is a CLI runtime"},
		{"present empty", `""`, "model must not be empty"},
		{"malformed", "haiku", `must be "<provider>/<model>"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := saveExternalWorkflows("engineering", []*types.WorkflowConfig{{
				Name:      "delivery",
				RawConfig: withModel(tc.model),
			}})
			if err == nil {
				t.Fatal("expected invalid v2 state model to be refused")
			}
			for _, want := range []string{"invalid workflow v2", "states.implementing.model", tc.wantErr} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %v, want it to contain %q", err, want)
				}
			}
			if _, statErr := os.Stat(filepath.Join(configDir, "workspaces", "engineering", "workflows", "delivery.yaml")); !os.IsNotExist(statErr) {
				t.Fatalf("refused workflow was written (stat err = %v)", statErr)
			}
		})
	}

	t.Run("http push returns 400 naming the state", func(t *testing.T) {
		s, _ := NewTestServerWithConfig(t, &types.HubConfig{Token: "test-token"}, "", "", "")
		rr := pushStageModelTestRequest(t, s, "/api/workspaces/engineering/workflows", map[string]interface{}{
			"workflows": []map[string]interface{}{{"name": "delivery", "rawConfig": withModel("codex/x")}},
		})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body = %s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "states.implementing.model") {
			t.Fatalf("body = %q, want it to name states.implementing.model", rr.Body.String())
		}
	})

	t.Run("valid model saved unchanged", func(t *testing.T) {
		raw := withModel("openai/gpt-5.5")
		if err := saveExternalWorkflows("engineering", []*types.WorkflowConfig{{
			Name:      "delivery",
			RawConfig: raw,
		}}); err != nil {
			t.Fatalf("save valid v2 state model: %v", err)
		}
		saved, err := os.ReadFile(filepath.Join(configDir, "workspaces", "engineering", "workflows", "delivery.yaml"))
		if err != nil {
			t.Fatalf("read saved workflow: %v", err)
		}
		if string(saved) != raw {
			t.Fatalf("saved workflow differs from submitted document:\n%s", saved)
		}
	})
}
