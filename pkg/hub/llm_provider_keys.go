package hub

import "github.com/elasticclaw/elasticclaw/pkg/types"

// providerKeyStatus reports whether a provider has a usable LLM key on a claw.
type providerKeyStatus int

const (
	providerKeyOK       providerKeyStatus = iota
	providerKeyNone                       // no llm_keys entry of the provider has a credential
	providerKeyNoAPIKey                   // the provider's resolved entry has no API key
)

// resolveLLMEnvKeys is the only rule that decides which llm_keys entry serves
// each LLM env var on a claw's VM: the selected key, then every default key,
// then every other key, taking only entries with a credential
// (llmKeyHasRequiredAPIKey) and the first entry per env var. It returns the
// chosen entries in export order. buildLLMKeyEnv exports exactly these and
// providerKey reads them, so the key a provider is registered with is always
// the key whose value is in its env var.
func resolveLLMEnvKeys(keys []*types.LLMKeyConfig, selectedKeyName string) []*types.LLMKeyConfig {
	var out []*types.LLMKeyConfig
	seen := map[string]bool{}
	take := func(k *types.LLMKeyConfig) {
		if envVar := k.EnvVarName(); !seen[envVar] {
			seen[envVar] = true
			out = append(out, k)
		}
	}
	if selectedKeyName != "" {
		for _, k := range keys {
			if k != nil && k.Name == selectedKeyName && llmKeyHasRequiredAPIKey(k) {
				take(k)
				break
			}
		}
	}
	for _, k := range keys {
		if llmKeyHasRequiredAPIKey(k) && k.Default {
			take(k)
		}
	}
	for _, k := range keys {
		if llmKeyHasRequiredAPIKey(k) {
			take(k)
		}
	}
	return out
}

// providerKey returns the entry resolveLLMEnvKeys picks for provider on a claw
// whose selected key is selectedKeyName. The provider match is exact, so a
// codex entry never serves openai.
//
// The key is non-nil only with providerKeyOK. anthropic and openai entries
// need an API key even when they carry an auth_profile, because their
// extra-provider auth sync pastes the key from the environment.
func providerKey(keys []*types.LLMKeyConfig, selectedKeyName, provider string) (*types.LLMKeyConfig, providerKeyStatus) {
	for _, k := range resolveLLMEnvKeys(keys, selectedKeyName) {
		if k.Provider != provider {
			continue
		}
		if (provider == "anthropic" || provider == "openai") && k.APIKey == "" {
			return nil, providerKeyNoAPIKey
		}
		return k, providerKeyOK
	}
	return nil, providerKeyNone
}
