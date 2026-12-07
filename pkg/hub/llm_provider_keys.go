package hub

import "github.com/elasticclaw/elasticclaw/pkg/types"

// providerKeyStatus reports whether a provider has a usable LLM key under the
// P2 rule applied by providerKey.
type providerKeyStatus int

const (
	providerKeyOK        providerKeyStatus = iota
	providerKeyNone                        // no llm_keys entry for the provider
	providerKeyAmbiguous                   // several entries, none with default: true
	providerKeyNoAPIKey                    // the chosen entry lacks the required credential
)

// providerKey applies the P2 rule: the first entry of the provider with
// Default, else its only entry, else none/ambiguous. The provider match is
// exact, so a codex entry never serves openai. Unlike resolveActiveKey it
// never falls back to "the first key with a credential".
//
// The key is non-nil only with providerKeyOK. anthropic and openai entries
// need an API key even when they carry an auth_profile, because their
// extra-provider auth sync reads the key from the environment; other
// providers use llmKeyHasRequiredAPIKey.
func providerKey(keys []*types.LLMKeyConfig, provider string) (*types.LLMKeyConfig, providerKeyStatus) {
	var chosen, only *types.LLMKeyConfig
	count := 0
	for _, k := range keys {
		if k == nil || k.Provider != provider {
			continue
		}
		count++
		if count == 1 {
			only = k
		}
		if k.Default {
			chosen = k
			break
		}
	}
	if chosen == nil {
		switch count {
		case 0:
			return nil, providerKeyNone
		case 1:
			chosen = only
		default:
			return nil, providerKeyAmbiguous
		}
	}
	switch provider {
	case "anthropic", "openai":
		if chosen.APIKey == "" {
			return nil, providerKeyNoAPIKey
		}
	default:
		if !llmKeyHasRequiredAPIKey(chosen) {
			return nil, providerKeyNoAPIKey
		}
	}
	return chosen, providerKeyOK
}
