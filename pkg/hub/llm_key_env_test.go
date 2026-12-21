package hub

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// llmKeyEnvFixture is one llm_keys shape and selected key name whose
// buildLLMKeyEnv output was captured in testdata/llm_key_env_golden.json before
// resolveLLMEnvKeys existed. The output must stay byte-identical.
type llmKeyEnvFixture struct {
	name     string
	keys     types.LLMKeysList
	selected string
}

func llmKeyEnvFixtures() []llmKeyEnvFixture {
	var out []llmKeyEnvFixture
	for _, fx := range bootstrapGoldenFixtures() {
		out = append(out,
			llmKeyEnvFixture{name: fx.name, keys: fx.keys, selected: fx.keyName},
			llmKeyEnvFixture{name: fx.name + "_no_selection", keys: fx.keys},
		)
	}
	return append(out,
		llmKeyEnvFixture{name: "two_anthropic_no_default", keys: types.LLMKeysList{
			{Name: "anthropic-a", Provider: "anthropic", APIKey: "sk-test-anthropic-a"},
			{Name: "anthropic-b", Provider: "anthropic", APIKey: "sk-test-anthropic-b"},
			{Name: "openai-prod", Provider: "openai", APIKey: "sk-test-openai", Default: true},
		}, selected: "openai-prod"},
		llmKeyEnvFixture{name: "oauth_default_and_api_key", keys: types.LLMKeysList{
			{Name: "anthropic-oauth", Provider: "anthropic", Default: true, AuthProfile: "anthropic-sub"},
			{Name: "anthropic-api", Provider: "anthropic", APIKey: "sk-test-anthropic"},
			{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai"},
		}, selected: "openai-main"},
		llmKeyEnvFixture{name: "default_without_credential", keys: types.LLMKeysList{
			{Name: "anthropic-empty", Provider: "anthropic", Default: true},
			{Name: "anthropic-api", Provider: "anthropic", APIKey: "sk-test-anthropic"},
		}},
		llmKeyEnvFixture{name: "selected_non_default_same_provider", keys: types.LLMKeysList{
			{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
			{Name: "anthropic-team", Provider: "anthropic", APIKey: "sk-test-anthropic-team"},
		}, selected: "anthropic-team"},
		llmKeyEnvFixture{name: "unknown_selection_two_defaults", keys: types.LLMKeysList{
			{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
			{Name: "anthropic-second", Provider: "anthropic", APIKey: "sk-test-anthropic-2", Default: true},
			{Name: "codex-main", Provider: "codex", APIKey: "sk-test-codex"},
			{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai"},
			{Name: "ollama-local", Provider: "ollama"},
		}, selected: "gone"},
	)
}

// TestProviderKeyMatchesExportedEnv pins the single source of truth: for every
// provider, the key providerKey accepts is the one whose value buildLLMKeyEnv
// exports into that provider's env var, so the extra auth block pastes the key
// providerKey validated.
func TestProviderKeyMatchesExportedEnv(t *testing.T) {
	for _, fx := range llmKeyEnvFixtures() {
		env := buildLLMKeyEnv(fx.keys, fx.selected)
		for _, provider := range []string{"anthropic", "openai", "codex", "grok", "fireworks", "ollama"} {
			key, status := providerKey(fx.keys, fx.selected, provider)
			if status != providerKeyOK {
				continue
			}
			if line := fmt.Sprintf("export %s=%q\n", key.EnvVarName(), key.APIKey); !strings.Contains(env, line) {
				t.Errorf("%s/%s: providerKey picked %q but the env does not export it:\n%s", fx.name, provider, key.Name, env)
			}
		}
	}
}

// TestBuildLLMKeyEnvGolden pins the env exports every claw's VM receives.
func TestBuildLLMKeyEnvGolden(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "llm_key_env_golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]string
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	for _, fx := range llmKeyEnvFixtures() {
		want, ok := golden[fx.name]
		if !ok {
			t.Fatalf("golden %s missing from testdata/llm_key_env_golden.json", fx.name)
		}
		if got := buildLLMKeyEnv(fx.keys, fx.selected); got != want {
			t.Errorf("%s: buildLLMKeyEnv =\n%s\nwant\n%s", fx.name, got, want)
		}
	}
}
