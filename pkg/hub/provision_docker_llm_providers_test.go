package hub

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	dockerpkg "github.com/elasticclaw/elasticclaw/pkg/provider/docker"
	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// Docker bootstrap wiring of claws.llm_providers (04-test-plan T-A3.8..T-A3.11),
// through the createDockerContainer seam.

var errLLMProvTestContainerStopped = errors.New("test container creation stopped")

// captureDockerEnv swaps the container seam for the test and returns a getter
// of the environment of the last container request.
func captureDockerEnv(t *testing.T) func() map[string]string {
	t.Helper()
	original := createDockerContainer
	t.Cleanup(func() { createDockerContainer = original })
	var got map[string]string
	createDockerContainer = func(_ *dockerpkg.Provider, _ context.Context, req types.CreateRequest) (*types.Instance, error) {
		got = req.Env
		return nil, errLLMProvTestContainerStopped
	}
	return func() map[string]string { return got }
}

func newDockerLLMProvidersServer(t *testing.T, keys types.LLMKeysList, providers any) (*Server, *sql.DB) {
	t.Helper()
	s, db, _ := newClawRetryTestServer(t, "provisioning")
	s.hubCfg.ClawToken = "claw-token"
	s.hubCfg.URL = "http://localhost:8080"
	s.hubCfg.LLMKeys = keys
	if _, err := db.Exec(`UPDATE claws SET llm_providers=? WHERE id='retry-claw'`, providers); err != nil {
		t.Fatal(err)
	}
	return s, db
}

func provisionDockerEnv(t *testing.T, s *Server) map[string]string {
	t.Helper()
	env := captureDockerEnv(t)
	err := s.provisionWithProvider(context.Background(), "docker", "retry-claw", types.CreateClawRequest{}, types.ProviderConfig{}, nil, nil)
	if !errors.Is(err, errLLMProvTestContainerStopped) {
		t.Fatalf("error = %v, want the container creation seam", err)
	}
	if env() == nil {
		t.Fatal("docker container creation was not reached")
	}
	return env()
}

func assertNoKeyValues(t *testing.T, env map[string]string, keys types.LLMKeysList, fields ...string) {
	t.Helper()
	for _, field := range fields {
		for _, key := range keys {
			if key.APIKey != "" && strings.Contains(env[field], key.APIKey) {
				t.Fatalf("%s carries the %s key value", field, key.Provider)
			}
			if strings.Contains(env[field], key.Name) {
				t.Fatalf("%s names key %q", field, key.Name)
			}
		}
	}
}

// T-A3.8: a two-provider claw gets the extra registration (its stored OpenAI
// stage ids seeded, no openai/* wildcard) in front of today's snippets, and
// keys reach the container exactly as before (P3).
func TestProvisionDockerRegistersExtraProviders(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keys      types.LLMKeysList
		providers string
		wantAuth  string
	}{
		{"anthropic initial plus openai",
			types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)},
			`["anthropic","openai"]`, "--profile-id openai:default"},
		{"openai initial plus anthropic",
			types.LLMKeysList{llmProvOpenAIKey("openai-team-alias", true), llmProvAnthropicKey(false)},
			`["openai","anthropic"]`, "--profile-id anthropic:default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db := newDockerLLMProvidersServer(t, tc.keys, tc.providers)
			if _, err := db.Exec(`UPDATE claws SET stage_models=? WHERE id='retry-claw'`, `["anthropic/claude-haiku-4-5","openai/gpt-5.4-mini"]`); err != nil {
				t.Fatal(err)
			}
			env := provisionDockerEnv(t, s)

			baseProvider := buildOpenClawProviderConfig(tc.keys, "")
			baseAuth := buildOpenClawAPIKeyAuthSyncShell(tc.keys, "")
			providerConfig := env["ELASTICCLAW_PROVIDER_CONFIG"]
			authSync := env["ELASTICCLAW_API_KEY_AUTH_SYNC"]
			if !strings.HasPrefix(providerConfig, buildOpenClawExtraProviderConfig([]string{"openai/gpt-5.4-mini"})+"\n") {
				t.Fatalf("ELASTICCLAW_PROVIDER_CONFIG lacks the openai/gpt-5.4-mini seed snippet:\n%s", providerConfig)
			}
			if !strings.HasSuffix(providerConfig, baseProvider) || providerConfig == baseProvider {
				t.Fatal("ELASTICCLAW_PROVIDER_CONFIG must be the extra snippet followed by today's provider config")
			}
			if !strings.Contains(authSync, tc.wantAuth) {
				t.Fatalf("ELASTICCLAW_API_KEY_AUTH_SYNC lacks %q:\n%s", tc.wantAuth, authSync)
			}
			if !strings.HasSuffix(authSync, baseAuth) || authSync == baseAuth {
				t.Fatal("ELASTICCLAW_API_KEY_AUTH_SYNC must end with today's initial-key auth sync")
			}
			if env["ELASTICCLAW_OAUTH_AUTH_SYNC"] != buildOpenClawOAuthAuthSyncShell(tc.keys, "") {
				t.Fatal("ELASTICCLAW_OAUTH_AUTH_SYNC changed")
			}
			if env["ELASTICCLAW_LLM_PROVIDER"] != resolveActiveProvider(tc.keys, "") {
				t.Fatalf("ELASTICCLAW_LLM_PROVIDER = %q", env["ELASTICCLAW_LLM_PROVIDER"])
			}
			assertNoKeyValues(t, env, tc.keys, "ELASTICCLAW_PROVIDER_CONFIG", "ELASTICCLAW_API_KEY_AUTH_SYNC", "ELASTICCLAW_OAUTH_AUTH_SYNC", "ELASTICCLAW_ONBOARD_FLAGS")
			for _, key := range tc.keys {
				if got := env[key.EnvVarName()]; got != key.APIKey {
					t.Fatalf("%s = %q, want the configured key exported as today", key.EnvVarName(), got)
				}
			}
		})
	}
}

// T-A3.9 and T-A3.11 (forged row): every row that does not yield a usable
// extra keeps today's four snippet values byte for byte.
func TestProvisionDockerSingleProviderUnchanged(t *testing.T) {
	anthropicOpenAI := types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}
	anthropicOnly := types.LLMKeysList{llmProvAnthropicKey(true)}
	for _, tc := range []struct {
		name      string
		keys      types.LLMKeysList
		providers any
	}{
		{"null", anthropicOpenAI, nil},
		{"single anthropic", anthropicOpenAI, `["anthropic"]`},
		{"mismatch openai on anthropic key", anthropicOpenAI, `["openai"]`},
		{"invalid json", anthropicOpenAI, `["anthropic",`},
		{"forged names", anthropicOpenAI, `["anthropic","openai; rm -rf /","OPENAI"]`},
		{"forged openai without its key", anthropicOnly, `["anthropic","openai"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newDockerLLMProvidersServer(t, tc.keys, tc.providers)
			env := provisionDockerEnv(t, s)
			for field, want := range map[string]string{
				"ELASTICCLAW_PROVIDER_CONFIG":   buildOpenClawProviderConfig(tc.keys, ""),
				"ELASTICCLAW_API_KEY_AUTH_SYNC": buildOpenClawAPIKeyAuthSyncShell(tc.keys, ""),
				"ELASTICCLAW_OAUTH_AUTH_SYNC":   buildOpenClawOAuthAuthSyncShell(tc.keys, ""),
				"ELASTICCLAW_ONBOARD_FLAGS":     buildOnboardFlags(tc.keys, "", env["OPENCLAW_DEFAULT_MODEL"]),
				"ELASTICCLAW_LLM_PROVIDER":      resolveActiveProvider(tc.keys, ""),
			} {
				if env[field] != want {
					t.Errorf("%s differs from today's builder:\ngot  %q\nwant %q", field, env[field], want)
				}
			}
			if strings.Contains(env["ELASTICCLAW_PROVIDER_CONFIG"], "openai/*") || strings.Contains(env["ELASTICCLAW_API_KEY_AUTH_SYNC"], "openai:default") {
				t.Fatal("an openai extra was emitted without a registrable openai provider")
			}
		})
	}
}

// T-A3.10: the restore/retry path reads the stored set again (same extras as
// at creation) and never rewrites it (A-D2), even after the hub keys change.
func TestProvisionStoredClawKeepsLLMProviders(t *testing.T) {
	// Spacing that a recompute (json.Marshal) would not produce.
	const stored = `["anthropic", "openai"]`
	keys := types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}
	s, db := newDockerLLMProvidersServer(t, keys, stored)
	s.hubCfg.Providers = map[string]types.ProviderConfig{"docker": {}}
	if _, err := db.Exec(`UPDATE claws SET provider='docker', template_files='{}' WHERE id='retry-claw'`); err != nil {
		t.Fatal(err)
	}
	env := captureDockerEnv(t)

	s.provisionStoredClaw("retry-claw")
	got := env()
	if got == nil {
		t.Fatal("stored docker claw did not reach Docker container creation")
	}
	want := buildOpenClawLLMBootstrap(keys, "", got["OPENCLAW_DEFAULT_MODEL"], []string{"anthropic", "openai"}, nil)
	if got["ELASTICCLAW_PROVIDER_CONFIG"] != want.ProviderConfig || got["ELASTICCLAW_API_KEY_AUTH_SYNC"] != want.APIKeyAuthSync {
		t.Fatal("restore did not register the same extras as at creation")
	}
	if !strings.Contains(got["ELASTICCLAW_API_KEY_AUTH_SYNC"], "openai:default") {
		t.Fatal("restore lost the openai extra")
	}
	if providers := llmProvClawProviders(t, db, "retry-claw"); !providers.Valid || providers.String != stored {
		t.Fatalf("llm_providers = %+v, want the stored value %q untouched", providers, stored)
	}
}
