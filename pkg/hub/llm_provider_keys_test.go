package hub

import (
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

func TestProviderKey(t *testing.T) {
	cases := []struct {
		name     string
		keys     types.LLMKeysList
		provider string
		want     string // key name; "" when none
		status   providerKeyStatus
	}{
		{
			name: "default entry wins over earlier entries",
			keys: types.LLMKeysList{
				{Name: "openai-a", Provider: "openai", APIKey: "sk-test-a"},
				{Name: "openai-b", Provider: "openai", APIKey: "sk-test-b", Default: true},
			},
			provider: "openai", want: "openai-b", status: providerKeyOK,
		},
		{
			name:     "only entry without default",
			keys:     types.LLMKeysList{{Name: "openai-only", Provider: "openai", APIKey: "sk-test-openai"}},
			provider: "openai", want: "openai-only", status: providerKeyOK,
		},
		{
			name:     "no entry",
			keys:     types.LLMKeysList{{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true}},
			provider: "openai", status: providerKeyNone,
		},
		{
			name:     "nil keys",
			provider: "anthropic", status: providerKeyNone,
		},
		{
			name: "two entries none default is ambiguous",
			keys: types.LLMKeysList{
				{Name: "openai-a", Provider: "openai", APIKey: "sk-test-a"},
				{Name: "openai-b", Provider: "openai", APIKey: "sk-test-b"},
			},
			provider: "openai", status: providerKeyAmbiguous,
		},
		{
			name: "two defaults first wins",
			keys: types.LLMKeysList{
				{Name: "anthropic-a", Provider: "anthropic", APIKey: "sk-test-a", Default: true},
				{Name: "anthropic-b", Provider: "anthropic", APIKey: "sk-test-b", Default: true},
			},
			provider: "anthropic", want: "anthropic-a", status: providerKeyOK,
		},
		{
			name:     "anthropic without api key",
			keys:     types.LLMKeysList{{Name: "anthropic-main", Provider: "anthropic", Default: true}},
			provider: "anthropic", status: providerKeyNoAPIKey,
		},
		{
			name:     "openai auth-profile-only entry has no api key",
			keys:     types.LLMKeysList{{Name: "openai-profile", Provider: "openai", AuthProfile: "openai-oauth", Default: true}},
			provider: "openai", status: providerKeyNoAPIKey,
		},
		{
			name:     "anthropic auth-profile-only entry has no api key",
			keys:     types.LLMKeysList{{Name: "anthropic-profile", Provider: "anthropic", AuthProfile: "claude-oauth"}},
			provider: "anthropic", status: providerKeyNoAPIKey,
		},
		{
			name: "default without api key does not fall back to another entry",
			keys: types.LLMKeysList{
				{Name: "openai-a", Provider: "openai", APIKey: "sk-test-a"},
				{Name: "openai-b", Provider: "openai", Default: true},
			},
			provider: "openai", status: providerKeyNoAPIKey,
		},
		{
			name:     "grok auth profile satisfies llmKeyHasRequiredAPIKey",
			keys:     types.LLMKeysList{{Name: "grok-oauth", Provider: "grok", AuthProfile: "grok-oauth"}},
			provider: "grok", want: "grok-oauth", status: providerKeyOK,
		},
		{
			name:     "ollama needs no credential",
			keys:     types.LLMKeysList{{Name: "ollama-local", Provider: "ollama"}},
			provider: "ollama", want: "ollama-local", status: providerKeyOK,
		},
		{
			name:     "fireworks without credential",
			keys:     types.LLMKeysList{{Name: "fireworks-main", Provider: "fireworks", Default: true}},
			provider: "fireworks", status: providerKeyNoAPIKey,
		},
		{
			name:     "codex entry never serves openai",
			keys:     types.LLMKeysList{{Name: "codex-main", Provider: "codex", APIKey: "sk-test-codex", Default: true}},
			provider: "openai", status: providerKeyNone,
		},
		{
			name: "no first-with-credential fallback to other providers",
			keys: types.LLMKeysList{
				{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
				{Name: "fireworks-main", Provider: "fireworks", APIKey: "sk-test-fireworks"},
			},
			provider: "openai", status: providerKeyNone,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, status := providerKey(tc.keys, tc.provider)
			if status != tc.status {
				t.Fatalf("status = %d, want %d", status, tc.status)
			}
			got := ""
			if key != nil {
				got = key.Name
			}
			if got != tc.want {
				t.Fatalf("key = %q, want %q", got, tc.want)
			}
		})
	}
}
