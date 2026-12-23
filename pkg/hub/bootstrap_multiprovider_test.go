package hub

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// Gap tests for the A2 multi-provider bootstrap (04-test-plan §2) that the
// tables in bootstrap_test.go do not reach: codex next to a registrable
// extra, partially usable sets, the bundle run end to end, legacy profile
// stripping and the bundle surviving the generated script.

// openClawRuntimeEntry is the OpenClaw-runtime entry the extra provider config
// writes for each seeded id (and the exact shape of Stage A's openai/* entry).
var openClawRuntimeEntry = map[string]any{"agentRuntime": map[string]any{"id": "openclaw"}}

func codexMultiProviderKeys() types.LLMKeysList {
	return types.LLMKeysList{
		{Name: "codex-main", Provider: "codex", AuthProfile: "codex-oauth", Default: true},
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
		{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai", Default: true},
	}
}

// envWithout returns os.Environ() minus the given variables, plus extra.
func envWithout(drop []string, extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(drop, name) {
			env = append(env, kv)
		}
	}
	return append(env, extra...)
}

func TestExtraLLMOpenAIStageModelsToSeed(t *testing.T) {
	// The default model openai/gpt-5.5 is also a stage model: it is left out
	// only when the active key is openai (the base builder writes its entry).
	stageModels := []string{"anthropic/claude-haiku-4-5", "openai/gpt-5.4-mini", "openai/gpt-5.5"}
	withDefault := []string{"openai/gpt-5.4-mini", "openai/gpt-5.5"}
	withoutDefault := []string{"openai/gpt-5.4-mini"}
	cases := []struct {
		name      string
		providers []string
		active    string
		extras    []string
		want      []string
	}{
		{"nil set", nil, "openai", nil, nil},
		{"single openai", []string{"openai"}, "openai", nil, withoutDefault},
		{"repeated openai", []string{"openai", "openai"}, "openai", nil, withoutDefault},
		{"openai extra", []string{"anthropic", "openai"}, "anthropic", []string{"openai"}, withDefault},
		{"openai in set without P2 key", []string{"anthropic", "openai"}, "anthropic", nil, nil},
		{"openai initial with anthropic extra", []string{"openai", "anthropic"}, "openai", []string{"anthropic"}, withoutDefault},
		{"openai initial with unusable anthropic", []string{"openai", "anthropic"}, "openai", nil, withoutDefault},
		{"codex initial with openai", []string{"codex", "openai"}, "codex", nil, nil},
		{"codex initial with openai and anthropic extra", []string{"codex", "openai", "anthropic"}, "codex", []string{"anthropic"}, nil},
		{"no openai in set", []string{"anthropic", "fireworks"}, "anthropic", nil, nil},
		{"openai active but not in set", []string{"anthropic", "fireworks"}, "openai", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := openAIStageModelsToSeed(tc.providers, tc.active, tc.extras, stageModels, "openai/gpt-5.5"); !slices.Equal(got, tc.want) {
				t.Fatalf("openAIStageModelsToSeed(%q, %q, %q) = %q, want %q", tc.providers, tc.active, tc.extras, got, tc.want)
			}
		})
	}
}

func TestExtraLLMProvidersCanonicalAndKeyRules(t *testing.T) {
	anthropic := types.LLMKeyConfig{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true}
	cases := []struct {
		name      string
		keys      types.LLMKeysList
		providers []string
		active    string
		want      []string
	}{
		{name: "codex initial keeps an anthropic extra", keys: codexMultiProviderKeys(), providers: []string{"codex", "anthropic"}, active: "codex", want: []string{"anthropic"}},
		{name: "codex initial drops openai but keeps anthropic", keys: codexMultiProviderKeys(), providers: []string{"codex", "openai", "anthropic"}, active: "codex", want: []string{"anthropic"}},
		{name: "openai initial drops codex", keys: codexMultiProviderKeys(), providers: []string{"openai", "codex"}, active: "openai"},
		{name: "codex is not a Stage A extra", keys: codexMultiProviderKeys(), providers: []string{"anthropic", "codex"}, active: "anthropic"},
		{name: "provider match is exact", keys: codexMultiProviderKeys(), providers: []string{"anthropic", "OpenAI"}, active: "anthropic"},
		{
			name: "default openai entry without any credential: the exported next entry",
			keys: types.LLMKeysList{
				&anthropic,
				{Name: "openai-a", Provider: "openai", APIKey: "sk-test-a"},
				{Name: "openai-b", Provider: "openai", Default: true},
			},
			providers: []string{"anthropic", "openai"}, active: "anthropic", want: []string{"openai"},
		},
		{
			name: "default openai entry wins among several",
			keys: types.LLMKeysList{
				&anthropic,
				{Name: "openai-a", Provider: "openai"},
				{Name: "openai-b", Provider: "openai", APIKey: "sk-test-b", Default: true},
			},
			providers: []string{"anthropic", "openai"}, active: "anthropic", want: []string{"openai"},
		},
		{
			name:      "openai with api key and auth profile is usable",
			keys:      types.LLMKeysList{&anthropic, {Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai", AuthProfile: "openai-oauth"}},
			providers: []string{"anthropic", "openai"}, active: "anthropic", want: []string{"openai"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extraLLMProviders(tc.keys, "", tc.providers, tc.active); !slices.Equal(got, tc.want) {
				t.Fatalf("extraLLMProviders = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestBootstrapBundleWithoutUsableExtraIsUnchanged covers multi-provider and
// mismatched stored sets that end up with nothing to register: every bundle
// field must stay today's builder output.
func TestBootstrapBundleWithoutUsableExtraIsUnchanged(t *testing.T) {
	anthropic := types.LLMKeyConfig{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true}
	cases := []struct {
		name         string
		keys         types.LLMKeysList
		keyName      string
		defaultModel string
		providers    []string
	}{
		{"openai without key", types.LLMKeysList{&anthropic}, "anthropic-main", "anthropic/claude-sonnet-4-6", []string{"anthropic", "openai"}},
		{"openai auth profile only", types.LLMKeysList{&anthropic,
			{Name: "openai-profile", Provider: "openai", AuthProfile: "openai-oauth", Default: true},
		}, "anthropic-main", "anthropic/claude-sonnet-4-6", []string{"anthropic", "openai"}},
		{"only unsupported extras", types.LLMKeysList{&anthropic,
			{Name: "fireworks-main", Provider: "fireworks", APIKey: "sk-test-fireworks"},
			{Name: "grok-main", Provider: "grok", APIKey: "sk-test-grok"},
			{Name: "ollama-local", Provider: "ollama"},
		}, "anthropic-main", "anthropic/claude-sonnet-4-6", []string{"anthropic", "fireworks", "grok", "ollama"}},
		{"codex initial with openai", codexMultiProviderKeys(), "codex-main", defaultCodexModel, []string{"codex", "openai"}},
		{"stored anthropic on an openai key", multiProviderKeys(), "openai-main", "openai/gpt-5.5", []string{"anthropic"}},
		{"stored anthropic on a codex key", codexMultiProviderKeys(), "codex-main", defaultCodexModel, []string{"anthropic", "anthropic"}},
		{"stored codex on an anthropic key", multiProviderKeys(), "anthropic-main", "anthropic/claude-sonnet-4-6", []string{"codex"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			today := todayOpenClawLLMBootstrap(tc.keys, tc.keyName, tc.defaultModel)
			if got := buildOpenClawLLMBootstrap(tc.keys, tc.keyName, tc.defaultModel, tc.providers, nil); got != today {
				t.Fatalf("bundle differs from today's builders:\ngot  %+v\nwant %+v", got, today)
			}
		})
	}
}

func TestBuildOpenClawLLMBootstrapPartialExtras(t *testing.T) {
	t.Run("codex initial with anthropic extra", func(t *testing.T) {
		keys := codexMultiProviderKeys()
		today := todayOpenClawLLMBootstrap(keys, "codex-main", defaultCodexModel)
		b := buildOpenClawLLMBootstrap(keys, "codex-main", defaultCodexModel, []string{"codex", "openai", "anthropic"}, []string{"openai/gpt-5.4-mini"})
		if b.ProviderConfig != today.ProviderConfig {
			t.Fatalf("codex initial must not seed openai/ stage ids:\n%s", b.ProviderConfig)
		}
		if today.APIKeyAuthSync != "" {
			t.Fatalf("today's codex API-key auth sync is expected to be empty, got %q", today.APIKeyAuthSync)
		}
		if want := buildOpenClawExtraAPIKeyAuthSyncShell(keys, "", []string{"anthropic"}); want == "" || b.APIKeyAuthSync != want {
			t.Fatalf("APIKeyAuthSync = %q, want the anthropic extra block only", b.APIKeyAuthSync)
		}
		assertNotContains(t, b.APIKeyAuthSync, "--provider openai", "an openai block next to codex")
		if b.OAuthAuthSync != today.OAuthAuthSync || b.OAuthAuthSync == "" || b.OnboardFlags != today.OnboardFlags || b.Provider != "codex" {
			t.Fatalf("OAuthAuthSync, OnboardFlags or Provider changed: %+v", b)
		}
	})
	t.Run("openai initial with unusable anthropic still seeds its stage ids", func(t *testing.T) {
		keys := types.LLMKeysList{
			{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai", Default: true},
			{Name: "anthropic-profile", Provider: "anthropic", AuthProfile: "claude-oauth"},
		}
		today := todayOpenClawLLMBootstrap(keys, "openai-main", "openai/gpt-5.5")
		b := buildOpenClawLLMBootstrap(keys, "openai-main", "openai/gpt-5.5", []string{"openai", "anthropic"}, []string{"anthropic/claude-haiku-4-5", "openai/gpt-5.4-mini"})
		if b.ProviderConfig != buildOpenClawExtraProviderConfig([]string{"openai/gpt-5.4-mini"})+"\n"+today.ProviderConfig {
			t.Fatalf("ProviderConfig is not the seed snippet + today's snippet:\n%s", b.ProviderConfig)
		}
		if b.APIKeyAuthSync != today.APIKeyAuthSync {
			t.Fatalf("APIKeyAuthSync = %q, want today's %q", b.APIKeyAuthSync, today.APIKeyAuthSync)
		}
	})
}

// runOpenClawConfig runs a provider config snippet with bash -c, as the bridge
// does, against home and returns the resulting openclaw.json bytes.
func runOpenClawConfig(t *testing.T, snippet, home string, env ...string) []byte {
	t.Helper()
	cmd := exec.Command("bash", "-c", snippet)
	cmd.Env = append(envWithout([]string{"HOME", "OPENCLAW_DEFAULT_MODEL", "ELASTICCLAW_GATEWAY_PASSWORD"}, "HOME="+home), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run provider config: %v\n%s", err, out)
	}
	data, err := os.ReadFile(filepath.Join(home, ".openclaw", "openclaw.json"))
	if err != nil {
		t.Fatalf("read openclaw.json: %v", err)
	}
	return data
}

func writeOpenClawConfig(t *testing.T, home string, config map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, ".openclaw"), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".openclaw", "openclaw.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func agentDefaultsOf(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatalf("parse openclaw.json: %v\n%s", err, data)
	}
	agents, _ := config["agents"].(map[string]any)
	defaults, _ := agents["defaults"].(map[string]any)
	if defaults == nil {
		t.Fatalf("openclaw.json has no agents.defaults:\n%s", data)
	}
	return defaults
}

// TestBootstrapMultiProviderProviderConfigEndToEnd runs the joined
// ProviderConfig (extra snippet first, base snippet last) and checks that the
// base patch keeps the seeded ids, the default model and its own entry, and
// that a rerun (checkpoint restore) leaves the file byte-identical.
func TestBootstrapMultiProviderProviderConfigEndToEnd(t *testing.T) {
	requireBashAndPython(t)
	keys := multiProviderKeys()

	t.Run("anthropic initial with openai extra", func(t *testing.T) {
		snippet := buildOpenClawLLMBootstrap(keys, "anthropic-main", "anthropic/claude-sonnet-4-6", []string{"anthropic", "openai"}, []string{"anthropic/claude-haiku-4-5", "openai/gpt-5.5"}).ProviderConfig
		home := t.TempDir()
		writeOpenClawConfig(t, home, map[string]any{"agents": map[string]any{"defaults": map[string]any{
			"model":  "anthropic/claude-sonnet-4-6",
			"models": map[string]any{"anthropic/claude-opus-5": map[string]any{}},
		}}})
		env := "OPENCLAW_DEFAULT_MODEL=anthropic/claude-sonnet-4-6"
		first := runOpenClawConfig(t, snippet, home, env)
		defaults := agentDefaultsOf(t, first)
		if defaults["model"] != "anthropic/claude-sonnet-4-6" {
			t.Fatalf("default model = %v", defaults["model"])
		}
		want := map[string]any{"anthropic/claude-opus-5": map[string]any{}, "openai/gpt-5.5": openClawRuntimeEntry}
		if !reflect.DeepEqual(defaults["models"], want) {
			t.Fatalf("models = %#v, want %#v", defaults["models"], want)
		}
		if second := runOpenClawConfig(t, snippet, home, env); string(second) != string(first) {
			t.Fatalf("rerun changed openclaw.json:\n%s\n---\n%s", first, second)
		}
	})
	t.Run("openai initial with anthropic extra", func(t *testing.T) {
		snippet := buildOpenClawLLMBootstrap(keys, "openai-main", "openai/gpt-5.5", []string{"openai", "anthropic"}, []string{"openai/gpt-5.4-mini", "openai/gpt-5.5"}).ProviderConfig
		home := t.TempDir()
		env := "OPENCLAW_DEFAULT_MODEL=openai/gpt-5.5"
		first := runOpenClawConfig(t, snippet, home, env)
		defaults := agentDefaultsOf(t, first)
		if defaults["model"] != "openai/gpt-5.5" {
			t.Fatalf("default model = %v", defaults["model"])
		}
		want := map[string]any{"openai/gpt-5.4-mini": openClawRuntimeEntry, "openai/gpt-5.5": openClawRuntimeEntry}
		if !reflect.DeepEqual(defaults["models"], want) {
			t.Fatalf("models = %#v, want %#v", defaults["models"], want)
		}
		if second := runOpenClawConfig(t, snippet, home, env); string(second) != string(first) {
			t.Fatalf("rerun changed openclaw.json:\n%s\n---\n%s", first, second)
		}
	})
}

func TestBootstrapExtraProviderConfigExistingWildcard(t *testing.T) {
	requireBashAndPython(t)
	snippet := buildOpenClawExtraProviderConfig([]string{"openai/gpt-5.5"})
	modelsAfter := func(t *testing.T, models map[string]any) (map[string]any, []byte, string) {
		t.Helper()
		home := t.TempDir()
		writeOpenClawConfig(t, home, map[string]any{"agents": map[string]any{"defaults": map[string]any{"models": models}}})
		data := runOpenClawConfig(t, snippet, home)
		got, _ := agentDefaultsOf(t, data)["models"].(map[string]any)
		return got, data, home
	}

	t.Run("Stage A wildcard removed, other entries kept", func(t *testing.T) {
		got, _, _ := modelsAfter(t, map[string]any{"openai/*": openClawRuntimeEntry, "anthropic/claude-opus-5": map[string]any{}})
		want := map[string]any{"openai/gpt-5.5": openClawRuntimeEntry, "anthropic/claude-opus-5": map[string]any{}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("models = %#v, want %#v", got, want)
		}
	})
	t.Run("user-modified wildcard kept", func(t *testing.T) {
		modified := map[string]any{"alias": "gpt", "agentRuntime": map[string]any{"id": "openclaw"}}
		got, _, _ := modelsAfter(t, map[string]any{"openai/*": modified})
		want := map[string]any{"openai/*": modified, "openai/gpt-5.5": openClawRuntimeEntry}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("models = %#v, want %#v", got, want)
		}
	})
	t.Run("non-dict wildcard kept", func(t *testing.T) {
		got, _, _ := modelsAfter(t, map[string]any{"openai/*": "bad"})
		want := map[string]any{"openai/*": "bad", "openai/gpt-5.5": openClawRuntimeEntry}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("models = %#v, want %#v", got, want)
		}
	})
	t.Run("rerun on an existing map is stable", func(t *testing.T) {
		_, first, home := modelsAfter(t, map[string]any{"openai/gpt-5.5": openClawRuntimeEntry})
		if second := runOpenClawConfig(t, snippet, home); string(second) != string(first) {
			t.Fatalf("rerun changed openclaw.json:\n%s\n---\n%s", first, second)
		}
	})
}

func authProfilesPath(home string) string {
	return filepath.Join(home, ".openclaw", "agents", "main", "agent", "auth-profiles.json")
}

// recordingOpenClaw records each call's argv to $HOME/argv.
const recordingOpenClaw = "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$HOME/argv\"\ncat >/dev/null\n"

func runExtraAPIKeyAuthSync(t *testing.T, shell, home, path string, env ...string) string {
	t.Helper()
	cmd := exec.Command("bash", "-c", shell)
	cmd.Env = append(envWithout([]string{"HOME", "PATH", "OPENAI_API_KEY", "ANTHROPIC_API_KEY"}, "HOME="+home, "PATH="+path), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run extra auth sync: %v\n%s", err, out)
	}
	return string(out)
}

func TestExtraAPIKeyAuthSyncStripsLegacyProfiles(t *testing.T) {
	requireBashAndPython(t)
	shell := buildOpenClawExtraAPIKeyAuthSyncShell(multiProviderKeys(), "", []string{"openai"})
	writeAuth := func(t *testing.T, home string, auth map[string]any) {
		t.Helper()
		p := authProfilesPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(auth)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("legacy anthropic and the provider's profiles removed, others kept", func(t *testing.T) {
		home, path := fakeOpenClawHome(t, recordingOpenClaw)
		writeAuth(t, home, map[string]any{
			"version": float64(1),
			"profiles": map[string]any{
				"anthropic:default": map[string]any{"provider": "anthropic", "type": "api_key"},
				"grok:default":      map[string]any{"provider": "grok", "type": "api_key"},
				"openai:legacy":     map[string]any{"provider": "openai", "type": "api_key"},
			},
			"order": map[string]any{"anthropic": []any{"anthropic:default"}, "grok": []any{"grok:default"}, "openai": []any{"openai:legacy"}},
		})
		runExtraAPIKeyAuthSync(t, shell, home, path, "OPENAI_API_KEY=sk-test-openai")
		data, err := os.ReadFile(authProfilesPath(home))
		if err != nil {
			t.Fatalf("auth-profiles.json removed although a grok profile remains: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{
			"version":  float64(1),
			"profiles": map[string]any{"grok:default": map[string]any{"provider": "grok", "type": "api_key"}},
			"order":    map[string]any{"grok": []any{"grok:default"}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("auth-profiles.json = %#v, want %#v", got, want)
		}
		if argv, _ := os.ReadFile(filepath.Join(home, "argv")); !strings.Contains(string(argv), "--provider openai --profile-id openai:default") {
			t.Fatalf("openai key not pasted: %q", argv)
		}
	})
	t.Run("paste succeeds despite a restored legacy anthropic profile", func(t *testing.T) {
		// OpenClaw 2026.9.4 refuses every auth operation while an Anthropic
		// profile remains in the legacy file; the stub reproduces that.
		blocking := "#!/bin/sh\nif grep -q anthropic \"$HOME/.openclaw/agents/main/agent/auth-profiles.json\" 2>/dev/null; then echo 'requires legacy credential migration' >&2; cat >/dev/null; exit 1; fi\nprintf '%s\\n' \"$*\" >> \"$HOME/argv\"\ncat >/dev/null\n"
		home, path := fakeOpenClawHome(t, blocking)
		writeAuth(t, home, map[string]any{
			"profiles": map[string]any{"anthropic:default": map[string]any{"provider": "anthropic", "type": "api_key"}},
			"order":    map[string]any{"anthropic": []any{"anthropic:default"}},
		})
		out := runExtraAPIKeyAuthSync(t, shell, home, path, "OPENAI_API_KEY=sk-test-openai")
		if strings.Contains(out, "paste failed") {
			t.Fatalf("extra paste blocked by the legacy anthropic profile: %s", out)
		}
		if argv, _ := os.ReadFile(filepath.Join(home, "argv")); !strings.Contains(string(argv), "--provider openai --profile-id openai:default") {
			t.Fatalf("openai key not pasted: %q", argv)
		}
	})
	t.Run("file removed when only the provider's profiles remain", func(t *testing.T) {
		home, path := fakeOpenClawHome(t, recordingOpenClaw)
		writeAuth(t, home, map[string]any{
			"profiles": map[string]any{"openai:legacy": map[string]any{"provider": "openai"}},
			"order":    map[string]any{"openai": []any{"openai:legacy"}},
		})
		runExtraAPIKeyAuthSync(t, shell, home, path, "OPENAI_API_KEY=sk-test-openai")
		if _, err := os.Stat(authProfilesPath(home)); !os.IsNotExist(err) {
			t.Fatalf("auth-profiles.json still present: %v", err)
		}
	})
	t.Run("no legacy file still pastes", func(t *testing.T) {
		home, path := fakeOpenClawHome(t, recordingOpenClaw)
		runExtraAPIKeyAuthSync(t, shell, home, path, "OPENAI_API_KEY=sk-test-openai")
		if argv, _ := os.ReadFile(filepath.Join(home, "argv")); !strings.Contains(string(argv), "--provider openai") {
			t.Fatalf("openai key not pasted: %q", argv)
		}
	})
}

func TestExtraAPIKeyAuthSyncSkipsWithoutEnvKey(t *testing.T) {
	requireBashAndPython(t)
	shell := buildOpenClawExtraAPIKeyAuthSyncShell(multiProviderKeys(), "", []string{"openai", "anthropic"})
	for name, env := range map[string][]string{"unset": nil, "empty": {"OPENAI_API_KEY=", "ANTHROPIC_API_KEY="}} {
		t.Run(name, func(t *testing.T) {
			home, path := fakeOpenClawHome(t, recordingOpenClaw)
			if out := runExtraAPIKeyAuthSync(t, shell, home, path, env...); out != "" {
				t.Fatalf("unexpected output: %q", out)
			}
			if _, err := os.Stat(filepath.Join(home, "argv")); !os.IsNotExist(err) {
				t.Fatalf("openclaw was called without a key: %v", err)
			}
		})
	}
}

// TestBootstrapScriptCarriesMultiProviderSnippets checks that the joined
// multi-provider snippets reach the bridge environment byte-exact through the
// generated script, and that the script carries no key value or key name.
func TestBootstrapScriptCarriesMultiProviderSnippets(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	b := buildOpenClawLLMBootstrap(multiProviderKeys(), "anthropic-main", "anthropic/claude-sonnet-4-6", []string{"anthropic", "openai"}, []string{"anthropic/claude-haiku-4-5", "openai/gpt-5.5"})
	p := baseParams()
	p.LLMProvider, p.ProviderConfig, p.APIKeyAuthSync, p.OAuthAuthSync, p.OnboardFlags = b.Provider, b.ProviderConfig, b.APIKeyAuthSync, b.OAuthAuthSync, b.OnboardFlags
	script := GenerateReplicatedBootstrapScript(p)
	for _, secret := range []string{"sk-test-openai", "sk-test-anthropic", "openai-main", "anthropic-main"} {
		assertNotContains(t, script, secret, "a key value or key name")
	}
	for name, want := range map[string]string{
		"ELASTICCLAW_PROVIDER_CONFIG":   b.ProviderConfig,
		"ELASTICCLAW_API_KEY_AUTH_SYNC": b.APIKeyAuthSync,
	} {
		line := "export " + name + "=" + shellQuote(want)
		if !strings.Contains(script, line) {
			t.Fatalf("script does not export %s with the joined snippet", name)
		}
		out, err := exec.Command("bash", "-c", line+"\nprintf '%s' \"$"+name+"\"").Output()
		if err != nil {
			t.Fatalf("eval %s export: %v", name, err)
		}
		if string(out) != want {
			t.Fatalf("%s does not round-trip through the script:\n%s", name, out)
		}
	}
}
