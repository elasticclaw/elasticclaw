package hub

import (
	"database/sql"
	"log"
	"reflect"
	"strings"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	"github.com/elasticclaw/elasticclaw/pkg/types/convert"
	"gopkg.in/yaml.v3"
)

// Unit tests for the A3 provider-set derivation and accessors (04-test-plan
// §3). Fixture keys are fake; key names are distinctive so the warning and
// log assertions can check they never leak.

const (
	llmProvTestAnthropicValue = "sk-test-anthropic-SENTINEL"
	llmProvTestOpenAIValue    = "sk-test-openai-SENTINEL"
)

func llmProvAnthropicKey(def bool) *types.LLMKeyConfig {
	return &types.LLMKeyConfig{Name: "anthropic-team-alias", Provider: "anthropic", APIKey: llmProvTestAnthropicValue, Default: def}
}

func llmProvOpenAIKey(name string, def bool) *types.LLMKeyConfig {
	return &types.LLMKeyConfig{Name: name, Provider: "openai", APIKey: llmProvTestOpenAIValue + "-" + name, Default: def}
}

func llmProvCodexKey() *types.LLMKeyConfig {
	return &types.LLMKeyConfig{Name: "codex-oauth-alias", Provider: "codex", AuthProfile: "codex-oauth", Default: true}
}

func stageModel(id, model string) types.StageModelRef {
	return types.StageModelRef{StageID: id, Model: model, Present: true}
}

// captureLLMProviderLogs redirects the standard logger for the test.
func captureLLMProviderLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	var logs lockedBuffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &logs
}

// T-A3.3: the stored value is the initial provider first, then the distinct
// providers of present non-terminal stage models, sorted.
func TestClawLLMProvidersForCreate(t *testing.T) {
	anthropicOnly := &types.HubConfig{LLMKeys: types.LLMKeysList{llmProvAnthropicKey(true)}}
	anthropicAndOpenAI := &types.HubConfig{LLMKeys: types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}}
	openAIDefault := &types.HubConfig{LLMKeys: types.LLMKeysList{llmProvOpenAIKey("openai-team-alias", true), llmProvAnthropicKey(false)}}
	codex := &types.HubConfig{LLMKeys: types.LLMKeysList{llmProvCodexKey()}}

	for _, tc := range []struct {
		name         string
		cfg          *types.HubConfig
		defaultModel string
		llmKey       string
		stages       []types.StageModelRef
		want         string
	}{
		{name: "anthropic key without stage models", cfg: anthropicOnly, want: `["anthropic"]`},
		{name: "anthropic key plus openai stage", cfg: anthropicAndOpenAI,
			stages: []types.StageModelRef{stageModel("implement", "openai/gpt-5.5")},
			want:   `["anthropic","openai"]`},
		{name: "openai initial comes first", cfg: openAIDefault,
			stages: []types.StageModelRef{stageModel("plan", "anthropic/claude-sonnet-4-6")},
			want:   `["openai","anthropic"]`},
		{name: "named key decides the initial provider", cfg: openAIDefault, llmKey: "anthropic-team-alias",
			stages: []types.StageModelRef{stageModel("implement", "openai/gpt-5.5")},
			want:   `["anthropic","openai"]`},
		{name: "duplicates, initial and terminal models are not repeated", cfg: anthropicAndOpenAI,
			stages: []types.StageModelRef{
				stageModel("plan", "anthropic/claude-opus-4-1"),
				stageModel("implement", "openai/gpt-5.5"),
				stageModel("review", "openai/gpt-5.4-mini"),
				{StageID: "verify"},
				{StageID: "done", Model: "ollama/qwen2.5-coder:1.5b", Present: true, Terminal: true},
			},
			want: `["anthropic","openai"]`},
		{name: "stage providers sorted after the initial one", cfg: anthropicAndOpenAI,
			stages: []types.StageModelRef{
				stageModel("a", "openai/gpt-5.5"),
				stageModel("b", "ollama/qwen2.5-coder:1.5b"),
				stageModel("c", "fireworks/accounts/fireworks/models/x"),
			},
			want: `["anthropic","fireworks","ollama","openai"]`},
		{name: "invalid stage values skipped", cfg: anthropicAndOpenAI,
			stages: []types.StageModelRef{
				stageModel("a", "openai/a b"),
				stageModel("b", "claude"),
				stageModel("c", "codex/gpt-5.5"),
				stageModel("d", "OpenAI/gpt-5.5"),
				stageModel("e", ""),
			},
			want: `["anthropic"]`},
		{name: "codex key with openai model stays codex", cfg: codex, defaultModel: "openai/gpt-5.5", want: `["codex"]`},
		{name: "template model of another provider is the initial provider", cfg: anthropicOnly, defaultModel: "openai/gpt-5.5", want: `["openai"]`},
		{name: "no keys and no model", cfg: &types.HubConfig{}, want: ""},
		{name: "nil hub config", cfg: nil, want: ""},
		{name: "no keys, model without a valid provider", cfg: &types.HubConfig{}, defaultModel: "Bad Provider/x", want: ""},
		{name: "no keys, hub default model", cfg: &types.HubConfig{DefaultModel: "openai/gpt-5.5"}, want: `["openai"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := llmProvidersForCreate(tc.cfg, tc.defaultModel, tc.llmKey, tc.stages)
			if got != tc.want {
				t.Fatalf("llm_providers = %q, want %q", got, tc.want)
			}
			if got != "" {
				for _, secret := range []string{llmProvTestAnthropicValue, llmProvTestOpenAIValue, "alias", "gpt", "claude"} {
					if strings.Contains(got, secret) {
						t.Fatalf("llm_providers %q carries %q", got, secret)
					}
				}
			}
		})
	}

	if arg := llmProvidersArg(""); arg != nil {
		t.Fatalf("llmProvidersArg(\"\") = %#v, want SQL NULL (nil)", arg)
	}
	if arg := llmProvidersArg(`["anthropic"]`); arg != `["anthropic"]` {
		t.Fatalf("llmProvidersArg = %#v, want the JSON value", arg)
	}

	// The Server wrapper reads s.hubCfg under the lock and gives the same
	// answer as the snapshot function.
	s := &Server{hubCfg: anthropicAndOpenAI}
	got, warnings := s.clawLLMProvidersForCreate("", "", []types.StageModelRef{stageModel("implement", "openai/gpt-5.5")})
	if got != `["anthropic","openai"]` || len(warnings) != 0 {
		t.Fatalf("clawLLMProvidersForCreate = %q %q, want [anthropic openai] without warnings", got, warnings)
	}
}

const llmProvStageModelsV1 = `schema_version: v1
name: stage-models
provider: noop
stages:
  - id: plan
    entry: true
    model: anthropic/claude-sonnet-4-6
  - id: implement
    model: openai/gpt-5.5
  - id: review
    on_enter:
      judge:
        model: fireworks/accounts/fireworks/models/judge
        inputs: [git_diff]
  - id: verify
  - id: merged
    terminal: true
    triggers:
      - pr_merged: {}
`

const llmProvStageModelsPipelineYAML = `stages:
  - id: plan
    entry: true
    model: anthropic/claude-sonnet-4-6
  - id: implement
    model: openai/gpt-5.5
  - id: review
    on_enter:
      judge:
        model: fireworks/accounts/fireworks/models/judge
        inputs: [git_diff]
  - id: verify
  - id: merged
    terminal: true
    triggers:
      - pr_merged: {}
`

const llmProvStageModelsV2 = `schema_version: 2
name: stage-models
enabled: true
initial_state: plan
states:
  plan:
    phase: plan
    model: anthropic/claude-sonnet-4-6
  implement:
    phase: build
    model: openai/gpt-5.5
  verify:
    phase: review
  merged:
    phase: done
    terminal: true
`

// T-A3.4: the same provider set comes out of every workflow representation;
// the judge model inside on_enter never counts (A-D7).
func TestWorkflowStageModelsV1AndV2(t *testing.T) {
	var fromStages types.WorkflowConfig
	if err := yaml.Unmarshal([]byte(llmProvStageModelsV1), &fromStages); err != nil {
		t.Fatalf("parse v1 workflow: %v", err)
	}
	if len(fromStages.Stages) == 0 || fromStages.PipelineYAML != "" {
		t.Fatalf("v1 fixture must use Stages only: stages=%d pipeline=%q", len(fromStages.Stages), fromStages.PipelineYAML)
	}
	converted, err := convert.Convert(convert.KindWorkflow, []byte(llmProvStageModelsV1), convert.Options{To: "2"})
	if err != nil {
		t.Fatalf("convert v1 -> v2: %v", err)
	}

	cfg := &types.HubConfig{LLMKeys: types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}}
	for _, tc := range []struct {
		name string
		wf   *types.WorkflowConfig
	}{
		{"v1 stages", &fromStages},
		{"v1 pipeline yaml only", &types.WorkflowConfig{Name: "stage-models", PipelineYAML: llmProvStageModelsPipelineYAML}},
		{"v2 raw config", &types.WorkflowConfig{Name: "stage-models", RawConfig: llmProvStageModelsV2}},
		{"v1 converted to v2", &types.WorkflowConfig{Name: "stage-models", RawConfig: string(converted.Output)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs := workflowStageModels(tc.wf)
			var present []string
			for _, ref := range refs {
				if ref.Present {
					present = append(present, ref.StageID+"="+ref.Model)
				}
			}
			if len(present) != 2 {
				t.Fatalf("present stage models = %q, want plan and implement only (judge excluded)", present)
			}
			got, warnings := llmProvidersForCreate(cfg, "", "", refs)
			if got != `["anthropic","openai"]` {
				t.Fatalf("llm_providers = %q, want [\"anthropic\",\"openai\"]", got)
			}
			if len(warnings) != 0 {
				t.Fatalf("unexpected warnings %q", warnings)
			}
		})
	}

	if refs := workflowStageModels(nil); refs != nil {
		t.Fatalf("workflowStageModels(nil) = %+v, want nil", refs)
	}
	if refs := pipelineYAMLStageModels("  \n"); refs != nil {
		t.Fatalf("pipelineYAMLStageModels(blank) = %+v, want nil", refs)
	}
}

// T-A3.5: a provider that will not be registered still lands in the stored
// set and yields exactly one warning naming only the provider and a reason.
func TestClawLLMProvidersForCreateWarnings(t *testing.T) {
	for _, tc := range []struct {
		name        string
		keys        types.LLMKeysList
		stage       string
		wantStored  string
		wantWarning string
	}{
		{"none", types.LLMKeysList{llmProvAnthropicKey(true)}, "openai/gpt-5.5", `["anthropic","openai"]`,
			`[hub] Model provider "openai" from the workflow is not set up in this agent: no LLM key for this provider is configured.`},
		{"ambiguous", types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false), llmProvOpenAIKey("openai-personal-alias", false)},
			"openai/gpt-5.5", `["anthropic","openai"]`,
			`[hub] Model provider "openai" from the workflow is not set up in this agent: several LLM keys exist for this provider and none is its default.`},
		{"no api key", types.LLMKeysList{llmProvAnthropicKey(true), {Name: "openai-profile-alias", Provider: "openai", AuthProfile: "openai-profile"}},
			"openai/gpt-5.5", `["anthropic","openai"]`,
			`[hub] Model provider "openai" from the workflow is not set up in this agent: its LLM key has no API key.`},
		{"no api key for anthropic extra", types.LLMKeysList{llmProvOpenAIKey("openai-team-alias", true), {Name: "anthropic-empty-alias", Provider: "anthropic"}},
			"anthropic/claude-sonnet-4-6", `["openai","anthropic"]`,
			`[hub] Model provider "anthropic" from the workflow is not set up in this agent: its LLM key has no API key.`},
		{"out of scope provider", types.LLMKeysList{llmProvAnthropicKey(true), {Name: "fireworks-alias", Provider: "fireworks", APIKey: "sk-test-fireworks", Default: true}},
			"fireworks/accounts/fireworks/models/x", `["anthropic","fireworks"]`,
			`[hub] Model provider "fireworks" from the workflow is not set up in this agent: registering this provider is not supported yet.`},
		{"codex initial with openai stage", types.LLMKeysList{llmProvCodexKey(), llmProvOpenAIKey("openai-team-alias", true)},
			"openai/gpt-5.5", `["codex","openai"]`,
			`[hub] Model provider "openai" from the workflow is not set up in this agent: it would share the OpenAI runtime with the initial codex key; CLI runtimes are not supported.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &types.HubConfig{LLMKeys: tc.keys}
			stored, warnings := llmProvidersForCreate(cfg, "", "", []types.StageModelRef{stageModel("implement", tc.stage)})
			if stored != tc.wantStored {
				t.Fatalf("llm_providers = %q, want %q (provider kept despite the warning)", stored, tc.wantStored)
			}
			if len(warnings) != 1 || warnings[0] != tc.wantWarning {
				t.Fatalf("warnings = %q, want exactly [%q]", warnings, tc.wantWarning)
			}
			assertLLMProviderWarningIsSafe(t, warnings[0], tc.keys)
		})
	}

	// A usable extra, a stage on the initial key's provider and single-provider
	// sets never warn.
	for _, tc := range []struct {
		name         string
		keys         types.LLMKeysList
		defaultModel string
		stage        string
		want         string
	}{
		{"registrable openai extra", types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}, "", "openai/gpt-5.5", `["anthropic","openai"]`},
		{"stage on the active key provider", types.LLMKeysList{llmProvAnthropicKey(true)}, "openai/gpt-5.5", "anthropic/claude-sonnet-4-6", `["openai","anthropic"]`},
		{"single provider without key for it", types.LLMKeysList{}, "openai/gpt-5.5", "openai/gpt-5.4", `["openai"]`},
	} {
		t.Run("no warning/"+tc.name, func(t *testing.T) {
			stored, warnings := llmProvidersForCreate(&types.HubConfig{LLMKeys: tc.keys}, tc.defaultModel, "", []types.StageModelRef{stageModel("implement", tc.stage)})
			if stored != tc.want || len(warnings) != 0 {
				t.Fatalf("got %q %q, want %q without warnings", stored, warnings, tc.want)
			}
		})
	}
}

func assertLLMProviderWarningIsSafe(t *testing.T, warning string, keys types.LLMKeysList) {
	t.Helper()
	for _, key := range keys {
		if key == nil {
			continue
		}
		if key.Name != "" && strings.Contains(warning, key.Name) {
			t.Fatalf("warning %q names key %q", warning, key.Name)
		}
		if key.APIKey != "" && strings.Contains(warning, key.APIKey) {
			t.Fatalf("warning %q carries a key value", warning)
		}
		if key.AuthProfile != "" && strings.Contains(warning, key.AuthProfile) {
			t.Fatalf("warning %q names auth profile %q", warning, key.AuthProfile)
		}
	}
	lower := strings.ToLower(warning)
	for _, forbidden := range []string{"sk-test", "mark", "default: true", "set one", "hub.yaml", "llm_keys"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("warning %q contains %q", warning, forbidden)
		}
	}
}

// T-A3.5 (log part): an invalid stage model in a stored workflow is skipped
// with a line naming only the stage id; neither the model value nor any YAML
// parser text reaches the log.
func TestClawLLMProvidersForCreateLogsInvalidStageModelSafely(t *testing.T) {
	cfg := &types.HubConfig{LLMKeys: types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}}

	t.Run("invalid stage model", func(t *testing.T) {
		logs := captureLLMProviderLogs(t)
		bad := "openai/a b"
		wf := &types.WorkflowConfig{Name: "stored-before-stage-a", Stages: []types.WorkflowStage{
			{ID: "plan", Entry: true},
			{ID: "implement-x", Model: &bad},
			{ID: "merged", Terminal: true},
		}}
		stored, warnings := llmProvidersForCreate(cfg, "", "", workflowStageModels(wf))
		if stored != `["anthropic"]` || len(warnings) != 0 {
			t.Fatalf("got %q %q, want [anthropic] without warnings", stored, warnings)
		}
		out := logs.String()
		if !strings.Contains(out, `stage "implement-x"`) {
			t.Fatalf("log does not name the stage id: %q", out)
		}
		for _, leaked := range []string{"a b", "openai/a", "gpt"} {
			if strings.Contains(out, leaked) {
				t.Fatalf("log carries the model value (%q): %q", leaked, out)
			}
		}
	})

	t.Run("unparseable pipeline yaml", func(t *testing.T) {
		logs := captureLLMProviderLogs(t)
		if refs := pipelineYAMLStageModels("stages: [\n  - id: SECRET-STAGE-TEXT\n    model: openai/gpt-5.5\n"); refs != nil {
			t.Fatalf("refs = %+v, want nil for malformed YAML", refs)
		}
		out := logs.String()
		if !strings.Contains(out, "[llm-providers]") {
			t.Fatalf("missing static log line: %q", out)
		}
		for _, leaked := range []string{"SECRET-STAGE-TEXT", "gpt-5.5", "yaml:", "line 1", "line 2", "line 3"} {
			if strings.Contains(out, leaked) {
				t.Fatalf("log carries parser or workflow text (%q): %q", leaked, out)
			}
		}
	})

	t.Run("unparseable v2 raw config", func(t *testing.T) {
		logs := captureLLMProviderLogs(t)
		wf := &types.WorkflowConfig{Name: "broken-v2", RawConfig: "schema_version: 2\nname: broken-v2\ninitial_state: s\nstates:\n  s:\n    phase: build\n    bogus_key: SECRET-STATE-TEXT\n"}
		if refs := workflowStageModels(wf); refs != nil {
			t.Fatalf("refs = %+v, want nil", refs)
		}
		out := logs.String()
		if !strings.Contains(out, `workflow "broken-v2"`) {
			t.Fatalf("log does not name the workflow: %q", out)
		}
		for _, leaked := range []string{"SECRET-STATE-TEXT", "bogus_key", "yaml:", "line 1", "line 7"} {
			if strings.Contains(out, leaked) {
				t.Fatalf("log carries parser or workflow text (%q): %q", leaked, out)
			}
		}
	})
}

// T-A3.11: names read from the column are filtered by the provider-name
// pattern; invalid JSON reads as nil and is logged without the value.
func TestLoadClawLLMProvidersRawDropsForgedNames(t *testing.T) {
	s, db := newReaperTestServer(t, &types.HubConfig{})
	insert := func(id string, providers any) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,provider,status,created_at,llm_providers) VALUES(?,'tenant',?,'noop','connected',?,?)`,
			id, id, now(), providers); err != nil {
			t.Fatal(err)
		}
	}
	insert("null-claw", nil)
	insert("invalid-json", `["anthropic","openai" SECRET-INVALID`)
	insert("forged", `["anthropic","openai; rm -rf /","OPENAI","a\nb","`+strings.Repeat("x", 40)+`","`+strings.Repeat("y", 32)+`","fire-works2","-lead",""]`)
	insert("empty-array", `[]`)
	insert("not-strings", `[1,{"a":"b"}]`)

	logs := captureLLMProviderLogs(t)
	for _, tc := range []struct {
		id   string
		want []string
	}{
		{"null-claw", nil},
		{"missing-claw", nil},
		{"invalid-json", nil},
		{"forged", []string{"anthropic", strings.Repeat("y", 32), "fire-works2"}},
		{"empty-array", nil},
		{"not-strings", nil},
	} {
		if got := loadClawLLMProvidersRaw(s.db, tc.id); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("loadClawLLMProvidersRaw(%s) = %q, want %q", tc.id, got, tc.want)
		}
	}
	out := logs.String()
	if !strings.Contains(out, "ignoring invalid llm_providers value") {
		t.Fatalf("invalid JSON was not logged: %q", out)
	}
	if strings.Contains(out, "SECRET-INVALID") || strings.Contains(out, `"openai"`) {
		t.Fatalf("log carries the stored value: %q", out)
	}
}

// clawLLMProvidersFromRow (A4/A6 list and detail) and its one-claw wrapper:
// the stored array when valid, else the provider resolveClawLLMKey would
// compute, else nil.
func TestClawLLMProvidersFromRow(t *testing.T) {
	cfg := &types.HubConfig{
		DefaultModel: "anthropic/claude-sonnet-4-6",
		LLMKeys: types.LLMKeysList{
			llmProvAnthropicKey(true),
			llmProvOpenAIKey("openai-team-alias", false),
		},
	}
	valid := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	for _, tc := range []struct {
		name         string
		cfg          *types.HubConfig
		raw          sql.NullString
		llmKey       string
		defaultModel string
		want         []string
	}{
		{"stored array", cfg, valid(`["anthropic","openai"]`), "", "", []string{"anthropic", "openai"}},
		{"stored array is not recomputed", cfg, valid(`["openai"]`), "anthropic-team-alias", "anthropic/claude-sonnet-4-6", []string{"openai"}},
		{"stored names filtered", cfg, valid(`["anthropic","OPENAI","x y"]`), "", "", []string{"anthropic"}},
		{"stored empty array", cfg, valid(`[]`), "", "", nil},
		{"null uses the hub default key", cfg, sql.NullString{}, "", "", []string{"anthropic"}},
		{"null uses the named key", cfg, sql.NullString{}, "openai-team-alias", "", []string{"openai"}},
		{"invalid json falls back to the key", cfg, valid(`not json`), "openai-team-alias", "", []string{"openai"}},
		{"null, unknown key, claw model", cfg, sql.NullString{}, "gone-alias", "openai/gpt-5.5", []string{"openai"}},
		{"null, no keys, hub default model", &types.HubConfig{DefaultModel: "openai/gpt-5.5"}, sql.NullString{}, "", "", []string{"openai"}},
		{"null, nothing derivable", &types.HubConfig{}, sql.NullString{}, "", "", nil},
		{"null, nil config", nil, sql.NullString{}, "", "", nil},
		{"null, invalid provider name", &types.HubConfig{}, sql.NullString{}, "", "Bad Provider/x", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := clawLLMProvidersFromRow(tc.cfg, "claw-1", tc.raw, tc.llmKey, tc.defaultModel); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("clawLLMProvidersFromRow = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("invalid json is logged with the claw id", func(t *testing.T) {
		logs := captureLLMProviderLogs(t)
		clawLLMProvidersFromRow(cfg, "claw-1234abcd", valid(`not json`), "", "")
		if want := "claw " + shortID("claw-1234abcd") + ": ignoring invalid llm_providers value"; !strings.Contains(logs.String(), want) {
			t.Fatalf("log = %q, want it to contain %q", logs.String(), want)
		}
	})

	s, db := newReaperTestServer(t, cfg)
	if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,provider,status,created_at,llm_key,default_model,llm_providers) VALUES
		('stored','tenant','stored','noop','connected',?,'', '', '["anthropic","openai"]'),
		('legacy','tenant','legacy','noop','connected',?,'openai-team-alias','', NULL)`, now(), now()); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string][]string{"stored": {"anthropic", "openai"}, "legacy": {"openai"}, "missing": nil} {
		if got := s.clawLLMProviders(id); !reflect.DeepEqual(got, want) {
			t.Errorf("clawLLMProviders(%s) = %q, want %q", id, got, want)
		}
	}
}

// The four non-docker provisioning paths (daytona, exedev, lambda-microvms,
// replicated) have no injectable seam (04 §3 known gap). They all build their
// OpenClaw pieces as buildOpenClawLLMBootstrap(keys, llmKey, model,
// loadClawLLMProvidersRaw(db, id)); this covers that composition on stored
// rows, so a NULL or single-provider row keeps today's builders' output and a
// forged row cannot add an extra without a P2 key.
func TestStoredLLMProvidersDriveBootstrapBundle(t *testing.T) {
	s, db := newReaperTestServer(t, &types.HubConfig{})
	rows := map[string]any{
		"null":       nil,
		"single":     `["anthropic"]`,
		"mismatch":   `["openai"]`,
		"multi":      `["anthropic","openai"]`,
		"forged":     `["anthropic","openai; rm -rf /","OPENAI"]`,
		"invalid":    `{"anthropic":true}`,
		"no-p2-key":  `["anthropic","openai"]`,
		"ambiguous":  `["anthropic","openai"]`,
		"out-scope":  `["anthropic","fireworks"]`,
		"openai-1st": `["openai","anthropic"]`,
	}
	for id, providers := range rows {
		if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,provider,status,created_at,llm_providers) VALUES(?,'tenant',?,'replicated','connected',?,?)`,
			id, id, now(), providers); err != nil {
			t.Fatal(err)
		}
	}
	anthropicOpenAI := types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}
	anthropicOnly := types.LLMKeysList{llmProvAnthropicKey(true)}
	ambiguous := types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false), llmProvOpenAIKey("openai-personal-alias", false)}
	openAIFirst := types.LLMKeysList{llmProvOpenAIKey("openai-team-alias", true), llmProvAnthropicKey(false)}
	const model = "anthropic/claude-sonnet-4-6"

	for _, tc := range []struct {
		id       string
		keys     types.LLMKeysList
		model    string
		wantSame bool
		wantSeed bool
		wantAuth string
	}{
		{"null", anthropicOpenAI, model, true, false, ""},
		{"single", anthropicOpenAI, model, true, false, ""},
		{"mismatch", anthropicOpenAI, model, true, false, ""},
		{"forged", anthropicOpenAI, model, true, false, ""},
		{"invalid", anthropicOpenAI, model, true, false, ""},
		{"no-p2-key", anthropicOnly, model, true, false, ""},
		{"ambiguous", ambiguous, model, true, false, ""},
		{"out-scope", anthropicOpenAI, model, true, false, ""},
		{"multi", anthropicOpenAI, model, false, true, "--profile-id openai:default"},
		{"openai-1st", openAIFirst, "openai/gpt-5.5", false, true, "--profile-id anthropic:default"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			got := buildOpenClawLLMBootstrap(tc.keys, "", tc.model, loadClawLLMProvidersRaw(s.db, tc.id))
			baseProvider := buildOpenClawProviderConfig(tc.keys, "")
			baseAPIKey := buildOpenClawAPIKeyAuthSyncShell(tc.keys, "")
			if got.Provider != resolveActiveProvider(tc.keys, "") ||
				got.OAuthAuthSync != buildOpenClawOAuthAuthSyncShell(tc.keys, "") ||
				got.OnboardFlags != buildOnboardFlags(tc.keys, "", tc.model) {
				t.Fatalf("provider/oauth/onboard pieces differ from today's builders: %+v", got)
			}
			if tc.wantSame {
				if got.ProviderConfig != baseProvider || got.APIKeyAuthSync != baseAPIKey {
					t.Fatalf("bundle changed for %s:\nprovider=%q\nauth=%q", tc.id, got.ProviderConfig, got.APIKeyAuthSync)
				}
				return
			}
			if !strings.HasSuffix(got.ProviderConfig, baseProvider) || !strings.HasSuffix(got.APIKeyAuthSync, baseAPIKey) {
				t.Fatal("today's snippets must stay last")
			}
			if seeded := strings.Contains(got.ProviderConfig, "'openai/*'"); seeded != tc.wantSeed {
				t.Fatalf("openai/* wildcard present=%v, want %v", seeded, tc.wantSeed)
			}
			if !strings.Contains(got.APIKeyAuthSync, tc.wantAuth) {
				t.Fatalf("auth sync lacks %q:\n%s", tc.wantAuth, got.APIKeyAuthSync)
			}
			for _, secret := range []string{llmProvTestAnthropicValue, llmProvTestOpenAIValue, "team-alias"} {
				if strings.Contains(got.ProviderConfig, secret) || strings.Contains(got.APIKeyAuthSync, secret) {
					t.Fatalf("bootstrap snippet carries %q", secret)
				}
			}
		})
	}
}
