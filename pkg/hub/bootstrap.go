package hub

import (
	"fmt"
	"log"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// BootstrapParams holds all inputs needed to generate a bootstrap script.
// It is intentionally a pure value type — no DB, no server, no side effects.
type BootstrapParams struct {
	// Claw identity
	ClawID         string
	ClawName       string
	ClawToken      string
	ModelAuthToken string
	TemplateName   string

	// Hub connectivity
	HubURL string

	// OpenClaw config
	DefaultModel    string
	GatewayPassword string
	LLMProvider     string

	// claw-bridge binary source (HTTPS URL or OCI ref)
	BridgeURL string

	// Features
	Nix    bool
	Docker bool

	// TemplateFiles includes all template files (may contain flake.nix)
	TemplateFiles map[string]string

	// GitHub credential helper
	HubCfg      *types.HubConfig
	GitHubRepos []types.GitHubRepoAccess

	// Env injection
	LLMKeyEnv      string            // pre-built export lines
	ModelAuthEnv   string            // pre-built export lines for CLI-backed model auth state
	APIKeyAuthSync string            // shell script that persists API-key auth into OpenClaw's auth store
	OAuthAuthSync  string            // shell script that persists restored OAuth auth into OpenClaw's auth store
	LinearEnv      string            // pre-built export line
	ProviderConfig string            // python snippet to patch OpenClaw config
	OnboardFlags   string            // --auth-choice ... flags for openclaw onboard
	Env            map[string]string // custom env vars from workflow/factory secret_refs and template env
}

// bootstrapManagedEnvKeys lists values that the bootstrap script derives from
// dedicated parameters. Custom env must not override or duplicate them.
var bootstrapManagedEnvKeys = map[string]bool{
	"ELASTICCLAW_HUB_URL":            true,
	"ELASTICCLAW_CLAW_ID":            true,
	"ELASTICCLAW_CLAW_TOKEN":         true,
	"ELASTICCLAW_MODEL_AUTH_TOKEN":   true,
	"ELASTICCLAW_CLAW_NAME":          true,
	"ELASTICCLAW_TEMPLATE":           true,
	"ELASTICCLAW_GITHUB_REPOS":       true,
	"ELASTICCLAW_BOOTSTRAP":          true,
	"ELASTICCLAW_WAIT_FOR_WORKSPACE": true,
	"ELASTICCLAW_GATEWAY_PASSWORD":   true,
	"OPENCLAW_GATEWAY_PASSWORD":      true,
	"OPENCLAW_DEFAULT_MODEL":         true,
	"ELASTICCLAW_LLM_PROVIDER":       true,
	"ELASTICCLAW_NIX":                true,
	"ELASTICCLAW_DOCKER":             true,
	"ELASTICCLAW_PROVIDER_CONFIG":    true,
	"ELASTICCLAW_API_KEY_AUTH_SYNC":  true,
	"ELASTICCLAW_OAUTH_AUTH_SYNC":    true,
	"ELASTICCLAW_ONBOARD_FLAGS":      true,
	"LINEAR_API_KEY":                 true,
}

// shellVarNameRegex matches valid POSIX shell variable names.
var shellVarNameRegex = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// resolveActiveKey selects the active key by selected name, then default, then first.
func resolveActiveKey(keys []*types.LLMKeyConfig, selectedKeyName string) *types.LLMKeyConfig {
	for _, k := range keys {
		if k.Name == selectedKeyName && llmKeyHasRequiredAPIKey(k) {
			return k
		}
	}
	for _, k := range keys {
		if k.Default && llmKeyHasRequiredAPIKey(k) {
			return k
		}
	}
	if len(keys) > 0 {
		for _, k := range keys {
			if llmKeyHasRequiredAPIKey(k) {
				return k
			}
		}
	}
	return nil
}

func resolveActiveProvider(keys []*types.LLMKeyConfig, selectedKeyName string) string {
	if key := resolveActiveKey(keys, selectedKeyName); key != nil {
		return key.Provider
	}
	return ""
}

// distinctProviderCount returns how many distinct names providers holds.
func distinctProviderCount(providers []string) int {
	n := 0
	for i, p := range providers {
		if !slices.Contains(providers[:i], p) {
			n++
		}
	}
	return n
}

// openClawExtraAPIKeyProfiles is the closed table of providers a
// multi-provider claw can register as extras in Stage A, with the auth
// profile id their extra auth block writes.
var openClawExtraAPIKeyProfiles = map[string]string{
	"anthropic": "anthropic:default",
	"openai":    "openai:default",
}

// extraLLMProviders returns the providers of a multi-provider claw that get
// an extra OpenClaw auth block next to the active (initial) provider. It is
// nil when providers has at most one distinct entry, so single-provider and
// NULL claws keep today's bootstrap. Otherwise it keeps, in input order and
// without duplicates, each provider that differs from active also after
// canonicalization (codex and openai share a runtime), is anthropic or openai
// (the Stage A registration scope) and has a usable key (providerKey, the
// same entry buildLLMKeyEnv exports).
func extraLLMProviders(keys []*types.LLMKeyConfig, selectedKeyName string, providers []string, active string) []string {
	if distinctProviderCount(providers) <= 1 {
		return nil
	}
	var extras []string
	for _, p := range providers {
		if p == active || canonicalModelProvider(p) == canonicalModelProvider(active) || slices.Contains(extras, p) {
			continue
		}
		if _, ok := openClawExtraAPIKeyProfiles[p]; !ok {
			continue
		}
		if _, status := providerKey(keys, selectedKeyName, p); status != providerKeyOK {
			continue
		}
		extras = append(extras, p)
	}
	return extras
}

// seedOpenAIWildcard reports whether a multi-provider claw needs the
// agents.defaults.models["openai/*"] OpenClaw-runtime entry: openai is in the
// set and is either the active provider or an extra. A codex active key never
// seeds it because extraLLMProviders filters openai out next to codex.
func seedOpenAIWildcard(providers []string, active string, extras []string) bool {
	if distinctProviderCount(providers) <= 1 || !slices.Contains(providers, "openai") {
		return false
	}
	return active == "openai" || slices.Contains(extras, "openai")
}

// buildOpenClawExtraProviderConfig returns a python snippet that registers
// every openai/* model on the OpenClaw runtime (without it OpenClaw requires
// the codex harness for openai/* session models), or "" when seedOpenAI is
// false. It touches only the openai/* entry, is idempotent and carries no
// model id, key or workflow text. Anthropic needs no registration.
func buildOpenClawExtraProviderConfig(seedOpenAI bool) string {
	if !seedOpenAI {
		return ""
	}
	return `python3 << 'PYEOF'
import json, os
path = os.path.expanduser('~/.openclaw/openclaw.json')
os.makedirs(os.path.dirname(path), exist_ok=True)
try:
    with open(path) as f:
        config = json.load(f)
except Exception:
    config = {}
agent_defaults = config.setdefault('agents', {}).setdefault('defaults', {})
agent_models = agent_defaults.get('models')
if not isinstance(agent_models, dict):
    agent_models = {}
    agent_defaults['models'] = agent_models
entry = agent_models.get('openai/*')
if not isinstance(entry, dict):
    entry = {}
    agent_models['openai/*'] = entry
entry['agentRuntime'] = {'id': 'openclaw'}
with open(path, 'w') as f:
    json.dump(config, f, indent=2)
print('OpenClaw extra providers registered: openai')
PYEOF`
}

// buildOpenClawExtraAPIKeyAuthSyncShell returns one auth block per extra
// provider, in order: it strips the provider's legacy auth-profiles.json
// profiles (and any legacy Anthropic profile, which blocks every auth
// operation in OpenClaw 2026.9.4) and pastes the key from the provider's env var into OpenClaw's auth
// store. The key travels on stdin only and a failed paste only logs
// "[auth-sync] <provider>: paste failed", so the blocks never abort bootstrap.
// A block is skipped when its env var is empty at run time. The script names
// the env var only, never a key value or a key name.
func buildOpenClawExtraAPIKeyAuthSyncShell(keys []*types.LLMKeyConfig, selectedKeyName string, extras []string) string {
	var blocks []string
	for _, p := range extras {
		profileID, ok := openClawExtraAPIKeyProfiles[p]
		if !ok {
			continue
		}
		key, status := providerKey(keys, selectedKeyName, p)
		if status != providerKeyOK {
			continue
		}
		// The same entry buildLLMKeyEnv exported into this env var.
		envVar := key.EnvVarName()
		blocks = append(blocks, fmt.Sprintf(`if [ -n "${%[1]s:-}" ]; then
  python3 - <<'PYEOF'
import json, os
path = os.path.expanduser('~/.openclaw/agents/main/agent/auth-profiles.json')
try:
    with open(path) as f:
        auth = json.load(f)
except (FileNotFoundError, json.JSONDecodeError):
    auth = None
if isinstance(auth, dict):
    profiles = auth.get('profiles') or {}
    # OpenClaw refuses every auth operation while an Anthropic profile remains in
    # the legacy file, so drop those too before pasting an extra provider's key.
    legacy = {'anthropic', '%[2]s'}
    for name in [n for n, p in profiles.items() if isinstance(p, dict) and p.get('provider') in legacy]:
        profiles.pop(name)
    for provider in legacy:
        (auth.get('order') or {}).pop(provider, None)
    if profiles:
        with open(path, 'w') as f:
            json.dump(auth, f, indent=2)
    else:
        os.remove(path)
PYEOF
  printf '%%s\n' "${%[1]s}" | openclaw models auth paste-api-key --provider %[2]s --profile-id %[3]s || echo "[auth-sync] %[2]s: paste failed, continuing" >&2
fi`, envVar, p, profileID))
	}
	return strings.Join(blocks, "\n")
}

// joinShell joins two shell snippets with a newline, skipping empty ones.
// Without set -e the exit status of the result is that of b when b is set.
func joinShell(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n" + b
	}
}

// openClawLLMBootstrap holds the OpenClaw LLM pieces of a claw's bootstrap.
// RestoreReapply holds only the extra-provider snippets of ProviderConfig and
// APIKeyAuthSync, rerun after a checkpoint overlay that the bridge does not
// follow with its own snippet run; it is "" unless the claw has extras.
type openClawLLMBootstrap struct {
	Provider, ProviderConfig, APIKeyAuthSync, OAuthAuthSync, OnboardFlags, RestoreReapply string
}

// buildOpenClawLLMBootstrap builds the OpenClaw LLM pieces for a claw from the
// hub keys, its key name, default model and stored provider set (nil for a
// NULL column). Extra-provider snippets come first and today's builder output
// last, so the initial key still decides the exit status (a failing extra
// never aborts bootstrap). With at most one distinct provider every field is
// exactly today's builder output and RestoreReapply is "".
func buildOpenClawLLMBootstrap(keys []*types.LLMKeyConfig, llmKeyName, defaultModel string, providers []string) openClawLLMBootstrap {
	active := resolveActiveProvider(keys, llmKeyName)
	extras := extraLLMProviders(keys, llmKeyName, providers, active)
	extraConfig := buildOpenClawExtraProviderConfig(seedOpenAIWildcard(providers, active, extras))
	extraAuth := buildOpenClawExtraAPIKeyAuthSyncShell(keys, llmKeyName, extras)
	return openClawLLMBootstrap{
		Provider:       active,
		ProviderConfig: joinShell(extraConfig, buildOpenClawProviderConfig(keys, llmKeyName)),
		APIKeyAuthSync: joinShell(extraAuth, buildOpenClawAPIKeyAuthSyncShell(keys, llmKeyName)),
		OAuthAuthSync:  buildOpenClawOAuthAuthSyncShell(keys, llmKeyName),
		OnboardFlags:   buildOnboardFlags(keys, llmKeyName, defaultModel),
		RestoreReapply: joinShell(extraConfig, extraAuth),
	}
}

// buildOpenClawProviderConfig returns a python snippet that patches
// ~/.openclaw/openclaw.json with the agent default and gateway settings.
// Credentials are synced separately; see buildOpenClawAPIKeyAuthSyncShell.
// selectedKeyName is used to pick the active key (falls back to default, then first).
func buildOpenClawProviderConfig(keys []*types.LLMKeyConfig, selectedKeyName string) string {
	// Determine active key
	activeKey := resolveActiveKey(keys, selectedKeyName)
	grokOAuth := activeKey != nil && activeKey.Provider == "grok" && activeKey.AuthProfile != "" && activeKey.APIKey == ""
	codexSelected := activeKey != nil && activeKey.Provider == "codex"
	openAISelected := activeKey != nil && activeKey.Provider == "openai"
	grokOAuthLiteral := "False"
	if grokOAuth {
		grokOAuthLiteral = "True"
	}
	codexSelectedLiteral := "False"
	if codexSelected {
		codexSelectedLiteral = "True"
	}
	openAISelectedLiteral := "False"
	if openAISelected {
		openAISelectedLiteral = "True"
	}

	return fmt.Sprintf(`python3 << 'PYEOF'
import json, os
path = os.path.expanduser('~/.openclaw/openclaw.json')
os.makedirs(os.path.dirname(path), exist_ok=True)
try:
    with open(path) as f:
        config = json.load(f)
except FileNotFoundError:
    config = {}
except Exception:
    config = {}
model = os.environ.get('OPENCLAW_DEFAULT_MODEL', 'anthropic/claude-sonnet-4-6')
if %s and model.startswith('grok/'):
    model = 'xai/' + model.split('/', 1)[1]
if %s and model.startswith('codex/'):
    model = 'openai/' + model.split('/', 1)[1]
agent_defaults = config.setdefault('agents', {}).setdefault('defaults', {})
agent_defaults['model'] = model
agent_models = agent_defaults.get('models')
if isinstance(agent_models, dict):
    for key in list(agent_models.keys()):
        if 'kimi-k2p5' in key:
            agent_models.pop(key, None)
if %s:
    agent_defaults['thinkingDefault'] = 'medium'
    if not isinstance(agent_models, dict):
        agent_models = {}
        agent_defaults['models'] = agent_models
    model_config = agent_models.setdefault(model, {})
    if not isinstance(model_config, dict):
        model_config = {}
        agent_models[model] = model_config
    model_config['agentRuntime'] = {'id': 'codex'}
    config.setdefault('plugins', {}).setdefault('entries', {}).setdefault('codex', {})['enabled'] = True
if %s:
    if not isinstance(agent_models, dict):
        agent_models = {}
        agent_defaults['models'] = agent_models
    model_config = agent_models.setdefault(model, {})
    if not isinstance(model_config, dict):
        model_config = {}
        agent_models[model] = model_config
    model_config['agentRuntime'] = {'id': 'openclaw'}
# OpenClaw rejects the legacy top-level models provider catalog shape we used
# to write. Onboard handles provider auth; keep only agent default.
models = config.get('models')
if isinstance(models, dict) and any(k in models for k in ('providers', 'routers', 'mode')):
    config.pop('models', None)
if model.startswith('ollama/'):
    model_id = model.split('/', 1)[1]
    agent_defaults.setdefault('experimental', {})['localModelLean'] = True
    config.setdefault('models', {})['mode'] = 'merge'
    providers = config['models'].setdefault('providers', {})
    providers['ollama'] = {
        'baseUrl': 'http://ollama:11434',
        'api': 'ollama',
        'apiKey': 'OLLAMA_API_KEY',
        'models': [{
            'id': model_id,
            'name': model_id,
            'reasoning': False,
            'input': ['text'],
            'cost': {'input': 0, 'output': 0, 'cacheRead': 0, 'cacheWrite': 0},
            'contextWindow': 32768,
            'maxTokens': 1024,
            'params': {'num_ctx': 32768, 'thinking': False, 'keep_alive': '15m'},
            'compat': {'supportsTools': True, 'supportsUsageInStreaming': True},
        }],
    }
if model.startswith('grok/'):
    model_id = model.split('/', 1)[1]
    config.setdefault('models', {})['mode'] = 'merge'
    providers = config['models'].setdefault('providers', {})
    providers['grok'] = {
        'baseUrl': 'https://api.x.ai/v1',
        'api': 'openai',
        'apiKey': 'XAI_API_KEY',
        'models': [{
            'id': model_id,
            'name': model_id,
            'reasoning': True,
            'input': ['text', 'image'],
            'cost': {'input': 0, 'output': 0, 'cacheRead': 0, 'cacheWrite': 0},
            'contextWindow': 256000,
            'maxTokens': 32768,
            'compat': {'supportsTools': True, 'supportsUsageInStreaming': True},
        }],
    }
if model.startswith('fireworks/'):
    # OpenClaw 2026.9.x dropped the built-in Fireworks catalog (full-path
    # accounts/fireworks/models/* ids); register it as a custom provider so
    # the pinned model still resolves. The suffix is the native Fireworks
    # API model name. maxTokens covers reasoning plus the answer: at 8192
    # glm-5p3 spent the whole budget reasoning and never emitted a tool call.
    model_id = model.split('/', 1)[1]
    config.setdefault('models', {})['mode'] = 'merge'
    providers = config['models'].setdefault('providers', {})
    providers['fireworks'] = {
        'baseUrl': 'https://api.fireworks.ai/inference/v1',
        'api': 'openai-completions',
        'apiKey': '${FIREWORKS_API_KEY}',
        'models': [{
            'id': model_id,
            'name': model_id,
            'reasoning': True,
            'input': ['text'],
            'cost': {'input': 0, 'output': 0, 'cacheRead': 0, 'cacheWrite': 0},
            'contextWindow': 256000,
            'maxTokens': 32768,
            'compat': {'supportsTools': True, 'supportsUsageInStreaming': True},
        }],
    }
config.setdefault('gateway', {})['bind'] = 'loopback'
config['gateway']['port'] = 18789
gw_password = os.environ.get('ELASTICCLAW_GATEWAY_PASSWORD', '')
if gw_password:
    config['gateway']['auth'] = {'mode': 'password', 'password': gw_password}
    config['gateway']['remote'] = {'password': gw_password}
with open(path, 'w') as f:
    json.dump(config, f, indent=2)
print('OpenClaw config patched')
PYEOF`, grokOAuthLiteral, codexSelectedLiteral, codexSelectedLiteral, openAISelectedLiteral)
}

// buildOpenClawAPIKeyAuthSyncShell returns a shell snippet that persists
// direct API-key auth into OpenClaw's current auth store. OpenClaw 2026.9.4
// refuses every auth read ("requires legacy credential migration") while an
// Anthropic profile remains in the legacy auth-profiles.json, so the snippet
// first strips those profiles, e.g. from sandboxes restored from a checkpoint.
func buildOpenClawAPIKeyAuthSyncShell(keys []*types.LLMKeyConfig, selectedKeyName string) string {
	activeKey := resolveActiveKey(keys, selectedKeyName)
	if activeKey == nil || activeKey.Provider != "anthropic" || !llmKeyHasRequiredAPIKey(activeKey) {
		return ""
	}
	envVar := activeKey.EnvVarName()
	return fmt.Sprintf(`if [ -n "${%s:-}" ]; then
  python3 - <<'PYEOF'
import json, os
path = os.path.expanduser('~/.openclaw/agents/main/agent/auth-profiles.json')
try:
    with open(path) as f:
        auth = json.load(f)
except (FileNotFoundError, json.JSONDecodeError):
    auth = None
if isinstance(auth, dict):
    profiles = auth.get('profiles') or {}
    for name in [n for n, p in profiles.items() if isinstance(p, dict) and p.get('provider') == 'anthropic']:
        profiles.pop(name)
    (auth.get('order') or {}).pop('anthropic', None)
    if profiles:
        with open(path, 'w') as f:
            json.dump(auth, f, indent=2)
    else:
        os.remove(path)
PYEOF
  printf '%%s\n' "${%s}" | openclaw models auth paste-api-key --provider anthropic --profile-id anthropic:default
fi`, envVar, envVar)
}

// buildOpenClawOAuthAuthSyncShell returns a post-onboarding shell snippet that
// imports restored Grok CLI OAuth into OpenClaw's per-agent SQLite auth store.
// OpenClaw 2026.7.1-2 no longer reads credentials from auth-profiles.json at
// runtime, and its broad `doctor --fix` migration also changes unrelated config.
func buildOpenClawOAuthAuthSyncShell(keys []*types.LLMKeyConfig, selectedKeyName string) string {
	activeKey := resolveActiveKey(keys, selectedKeyName)
	if activeKey == nil || activeKey.AuthProfile == "" || activeKey.APIKey != "" {
		return ""
	}
	if activeKey.Provider == "codex" {
		return buildOpenClawCodexOAuthAuthSyncShell()
	}
	if activeKey.Provider != "grok" {
		return ""
	}
	return `set -euo pipefail
# Let OpenClaw create and migrate its own SQLite schema. The short-lived
# placeholder is replaced below before any gateway or model process starts.
printf '%s\n' 'elasticclaw-auth-store-initializer' | openclaw models auth paste-token --provider xai --profile-id xai:default --expires-in 1m >/dev/null
node <<'NODE'
const fs = require('fs');
const path = require('path');
const { DatabaseSync } = require('node:sqlite');

const home = process.env.HOME;
const grokAuthPath = path.join(home, '.grok', 'auth.json');
const grokAuth = JSON.parse(fs.readFileSync(grokAuthPath, 'utf8'));
const source = Object.values(grokAuth).find((entry) =>
  entry && typeof entry === 'object' && entry.key && entry.refresh_token
);
if (!source) {
  throw new Error('restored Grok OAuth credential is missing access or refresh token');
}

const dbPath = path.join(home, '.openclaw', 'agents', 'main', 'agent', 'openclaw-agent.sqlite');
if (!fs.existsSync(dbPath)) {
  throw new Error('OpenClaw agent auth database does not exist after auth-store initialization');
}
const db = new DatabaseSync(dbPath);
const table = db.prepare(
  "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'auth_profile_store'"
).get();
if (!table) {
  throw new Error('OpenClaw agent auth database has no auth_profile_store table');
}

const existing = db.prepare(
  "SELECT store_json FROM auth_profile_store WHERE store_key = 'primary'"
).get();
const store = existing ? JSON.parse(existing.store_json) : { version: 1, profiles: {} };
store.version = 1;
if (!store.profiles || typeof store.profiles !== 'object') store.profiles = {};
const parsedExpires = Date.parse(source.expires_at || '');
if (!Number.isFinite(parsedExpires)) {
  throw new Error('restored Grok OAuth credential is missing a valid expires_at timestamp');
}
store.profiles['xai:default'] = {
  type: 'oauth',
  provider: 'xai',
  access: source.key,
  // The hub owns xAI's rotating refresh token. Giving the same token to
  // multiple claws lets the first local refresh revoke every other copy.
  refresh: 'elasticclaw-managed',
  expires: parsedExpires,
};

const now = Date.now();
db.exec('BEGIN IMMEDIATE');
try {
  db.prepare(
    'INSERT INTO auth_profile_store (store_key, store_json, updated_at) ' +
    'VALUES (?, ?, ?) ' +
    'ON CONFLICT(store_key) DO UPDATE SET ' +
    'store_json = excluded.store_json, updated_at = excluded.updated_at'
  ).run('primary', JSON.stringify(store), now);
  db.exec('COMMIT');
} catch (error) {
  db.exec('ROLLBACK');
  throw error;
} finally {
  db.close();
}
NODE
openclaw config set 'auth.profiles["xai:default"]' '{"provider":"xai","mode":"oauth"}' --strict-json >/dev/null
openclaw models auth list --provider xai --json | node -e '
let input = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => { input += chunk; });
process.stdin.on("end", () => {
  const result = JSON.parse(input);
  if (!Array.isArray(result.profiles) || !result.profiles.some((profile) => profile.id === "xai:default" && profile.type === "oauth")) {
    throw new Error("OpenClaw did not load the migrated xai:default OAuth profile");
  }
});
'`
}

// buildOpenClawCodexOAuthAuthSyncShell verifies that OpenClaw discovers the
// restored Codex CLI credential as its canonical OpenAI auth profile. The
// current OpenClaw runtime reads openai:default from ~/.codex/auth.json, so this
// deliberately uses the supported CLI path instead of writing the SQLite store
// directly.
func buildOpenClawCodexOAuthAuthSyncShell() string {
	return `set -euo pipefail
node <<'NODE'
const fs = require('fs');
const path = require('path');

const authPath = path.join(process.env.HOME, '.codex', 'auth.json');
const auth = JSON.parse(fs.readFileSync(authPath, 'utf8'));
const tokens = auth && typeof auth === 'object' ? auth.tokens : null;
if (!tokens || typeof tokens.access_token !== 'string' || !tokens.access_token ||
    typeof tokens.refresh_token !== 'string' || !tokens.refresh_token) {
  throw new Error('restored Codex OAuth credential is missing access or refresh token');
}
NODE
openclaw models auth list --provider openai --json | node -e '
let input = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => { input += chunk; });
process.stdin.on("end", () => {
  const result = JSON.parse(input);
  if (!Array.isArray(result.profiles) || !result.profiles.some((profile) =>
    profile.id === "openai:default" && profile.type === "oauth"
  )) {
    throw new Error("OpenClaw did not discover the restored Codex OAuth profile");
  }
});
'
openclaw config set 'auth.profiles["openai:default"]' '{"provider":"openai","mode":"oauth"}' --strict-json >/dev/null`
}

// GenerateReplicatedBootstrapScript returns a minimal bash script that downloads
// claw-bridge and execs it with --bootstrap. All VM setup logic now lives inside
// claw-bridge itself (runBootstrap in cmd/claw-bridge/main.go).
//
// This is a pure function — same inputs always produce the same output.
// All I/O (DB reads, SSH, etc.) happens in bootstrapReplicated before calling this.
func GenerateReplicatedBootstrapScript(p BootstrapParams) string {
	nixFlag := "false"
	if p.Nix {
		nixFlag = "true"
	}
	dockerFlag := "false"
	if p.Docker {
		dockerFlag = "true"
	}
	// Encode the provider config python snippet as a single env var value so
	// claw-bridge can receive it without heredoc escaping issues.
	// We use a simple approach: if it's non-empty, pass it as ELASTICCLAW_PROVIDER_CONFIG.
	// The value may contain newlines; bash's export handles that fine.
	providerConfigLine := "# No provider config"
	if p.ProviderConfig != "" {
		// Escape for shell: use printf %q approach via parameter expansion in the
		// script. Simpler: write it as a heredoc into a temp file the claw-bridge
		// reads. But easiest: base64-encode it so there are no quoting issues.
		providerConfigLine = fmt.Sprintf("export ELASTICCLAW_PROVIDER_CONFIG=%s",
			shellQuote(p.ProviderConfig))
	}
	apiKeyAuthSyncLine := "# No API key auth sync"
	if p.APIKeyAuthSync != "" {
		apiKeyAuthSyncLine = fmt.Sprintf("export ELASTICCLAW_API_KEY_AUTH_SYNC=%s",
			shellQuote(p.APIKeyAuthSync))
	}
	oauthAuthSyncLine := "# No OAuth auth sync"
	if p.OAuthAuthSync != "" {
		oauthAuthSyncLine = fmt.Sprintf("export ELASTICCLAW_OAUTH_AUTH_SYNC=%s",
			shellQuote(p.OAuthAuthSync))
	}

	linearEnvLine := p.LinearEnv
	if linearEnvLine == "" {
		linearEnvLine = "# Linear not configured"
	}

	customEnvExports := "# No custom env vars"
	customEnvPersist := ""
	if len(p.Env) > 0 {
		var lines []string
		var persistLines []string
		keys := make([]string, 0, len(p.Env))
		for k := range p.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := p.Env[k]
			if bootstrapManagedEnvKeys[k] {
				continue
			}
			if !shellVarNameRegex.MatchString(k) {
				log.Printf("[bootstrap] WARNING: skipping invalid env var name %q", k)
				continue
			}
			lines = append(lines, fmt.Sprintf("export %s=%s", k, shellQuote(v)))
			persistLines = append(persistLines, fmt.Sprintf("  printf 'export %s=%%q\\n' \"$%s\"", k, k))
		}
		if len(lines) > 0 {
			customEnvExports = strings.Join(lines, "\n")
			customEnvPersist = strings.Join(persistLines, "\n")
		}
	}

	return fmt.Sprintf(`#!/bin/bash
set -euo pipefail

# ── Custom env vars (workflow/factory secret_refs, template env) ───────────────
%s
# ── Identity + credentials ────────────────────────────────────────────────────
export ELASTICCLAW_HUB_URL=%s
export ELASTICCLAW_CLAW_ID=%s
export ELASTICCLAW_CLAW_TOKEN=%s
export ELASTICCLAW_MODEL_AUTH_TOKEN=%s
export ELASTICCLAW_CLAW_NAME=%s
export ELASTICCLAW_TEMPLATE=%s
export ELASTICCLAW_GATEWAY_PASSWORD=%s
export OPENCLAW_GATEWAY_PASSWORD="$ELASTICCLAW_GATEWAY_PASSWORD"
export OPENCLAW_DEFAULT_MODEL=%s
export ELASTICCLAW_LLM_PROVIDER=%s
export ELASTICCLAW_NIX=%s
export ELASTICCLAW_DOCKER=%s
%s
%s
%s
%s
%s
export ELASTICCLAW_ONBOARD_FLAGS=%s
%s
# ── Install claw-bridge ───────────────────────────────────────────────────────
BRIDGE_SRC=%s
download_connector_once() {
  rm -f /tmp/claw-bridge
  if echo "$BRIDGE_SRC" | grep -qE '^https?://'; then
    curl -fsSL "$BRIDGE_SRC" -o /tmp/claw-bridge
  else
    # OCI ref — use oras
    if ! command -v oras &>/dev/null; then
      echo "Installing oras..."
      curl -sL https://github.com/oras-project/oras/releases/download/v1.2.2/oras_1.2.2_linux_amd64.tar.gz | tar xz -C /tmp
      sudo mv /tmp/oras /usr/local/bin/oras
    fi
    sudo apt-get install -y curl ca-certificates 2>/dev/null || true
    rm -rf /tmp/claw-bridge-dl
    mkdir -p /tmp/claw-bridge-dl && cd /tmp/claw-bridge-dl
    oras pull "$BRIDGE_SRC"
    BINARY=$(find /tmp/claw-bridge-dl -name 'claw-bridge*' -type f | head -1)
    if [ -z "$BINARY" ]; then
      echo "ERROR: ElasticClaw connector binary not found after oras pull"
      ls -la /tmp/claw-bridge-dl/
      return 1
    fi
    cp "$BINARY" /tmp/claw-bridge
    cd -
  fi
}

CONNECTOR_DELAYS=(5 10 20 40 60)
CONNECTOR_ATTEMPTS=6
for attempt in $(seq 1 "$CONNECTOR_ATTEMPTS"); do
  echo "Downloading ElasticClaw connector (attempt $attempt/$CONNECTOR_ATTEMPTS)..."
  if download_connector_once; then
    break
  fi
  if [ "$attempt" -eq "$CONNECTOR_ATTEMPTS" ]; then
    echo "ERROR: could not download ElasticClaw connector after $CONNECTOR_ATTEMPTS attempts"
    exit 1
  fi
  delay="${CONNECTOR_DELAYS[$((attempt-1))]}"
  echo "Retrying connector download in ${delay}s..."
  sleep "$delay"
done
chmod +x /tmp/claw-bridge
sudo mv /tmp/claw-bridge /usr/local/bin/claw-bridge
echo "ElasticClaw connector installed"

# ── Bootstrap + run ───────────────────────────────────────────────────────────
# claw-bridge --bootstrap installs Node.js, OpenClaw, configures the gateway,
# then transitions directly into the normal bridge connect loop.
# Persist env vars so bridge can be restarted later.
{
%s
  printf 'export ELASTICCLAW_HUB_URL=%%q\n' "$ELASTICCLAW_HUB_URL"
  printf 'export ELASTICCLAW_CLAW_ID=%%q\n' "$ELASTICCLAW_CLAW_ID"
  printf 'export ELASTICCLAW_CLAW_TOKEN=%%q\n' "$ELASTICCLAW_CLAW_TOKEN"
  printf 'export ELASTICCLAW_MODEL_AUTH_TOKEN=%%q\n' "$ELASTICCLAW_MODEL_AUTH_TOKEN"
  printf 'export ELASTICCLAW_CLAW_NAME=%%q\n' "$ELASTICCLAW_CLAW_NAME"
  printf 'export ELASTICCLAW_TEMPLATE=%%q\n' "$ELASTICCLAW_TEMPLATE"
  printf 'export ELASTICCLAW_GATEWAY_PASSWORD=%%q\n' "$ELASTICCLAW_GATEWAY_PASSWORD"
  printf 'export OPENCLAW_GATEWAY_PASSWORD=%%q\n' "$OPENCLAW_GATEWAY_PASSWORD"
} > "$HOME/.claw-bridge.env"
chmod 600 "$HOME/.claw-bridge.env"

# Run claw-bridge in bootstrap mode in the background, then wait until the
# bootstrap phase completes so the SSH session can exit and the hub can write
# template files.
export ELASTICCLAW_BOOTSTRAP=1
export ELASTICCLAW_BOOTSTRAP_NOTIFY_FILE="$HOME/.claw-bridge.bootstrap.ready"
rm -f "$ELASTICCLAW_BOOTSTRAP_NOTIFY_FILE"
cat > "$HOME/.claw-bridge-supervisor.sh" <<'EOF'
#!/bin/bash
. "$HOME/.claw-bridge.env"
export ELASTICCLAW_BOOTSTRAP ELASTICCLAW_BOOTSTRAP_NOTIFY_FILE
restarts=0
total_restarts=0
backoff=5
child=""
trap 'if [ -n "$child" ]; then kill "$child" 2>/dev/null; wait "$child" 2>/dev/null; fi; exit 0' TERM INT
while :; do
  started_at=$(date +%%s)
  export ELASTICCLAW_BRIDGE_RESTARTS="$total_restarts"
  /usr/local/bin/claw-bridge >> "$HOME/claw-bridge.log" 2>&1 &
  child=$!
  wait "$child"
  rc=$?
  child=""
  if [ "$rc" -eq 0 ]; then
    echo "[supervisor] claw-bridge exited cleanly"
    exit 0
  fi
  now=$(date +%%s)
  if [ $((now - started_at)) -ge 300 ]; then
    restarts=0
    backoff=5
  fi
  if [ "$restarts" -ge 3 ]; then
    echo "[supervisor] claw-bridge restart budget exhausted after 3 attempts"
    exit 1
  fi
  restarts=$((restarts + 1))
  total_restarts=$((total_restarts + 1))
  echo "[supervisor] claw-bridge exited (code=$rc); restarting (attempt $restarts/3) in ${backoff}s"
  unset ELASTICCLAW_BOOTSTRAP ELASTICCLAW_BOOTSTRAP_NOTIFY_FILE
  sleep "$backoff"
  backoff=$((backoff * 2))
done
EOF
chmod 700 "$HOME/.claw-bridge-supervisor.sh"
nohup "$HOME/.claw-bridge-supervisor.sh" >> "$HOME/claw-bridge.log" 2>&1 </dev/null &
BRIDGE_PID=$!
for _ in {1..1800}; do
  if [ -f "$ELASTICCLAW_BOOTSTRAP_NOTIFY_FILE" ]; then
    echo "claw-bridge bootstrap complete; bridge running in background"
    exit 0
  fi
  if ! kill -0 "$BRIDGE_PID" 2>/dev/null; then
    wait "$BRIDGE_PID"
    exit $?
  fi
  sleep 1
done
echo "ERROR: timed out waiting for claw-bridge bootstrap to complete"
exit 1
`,
		customEnvExports,
		shellQuote(p.HubURL), shellQuote(p.ClawID), shellQuote(p.ClawToken), shellQuote(p.ModelAuthToken), shellQuote(p.ClawName), shellQuote(p.TemplateName), shellQuote(p.GatewayPassword),
		shellQuote(p.DefaultModel), shellQuote(p.LLMProvider), shellQuote(nixFlag), shellQuote(dockerFlag),
		p.LLMKeyEnv, p.ModelAuthEnv, linearEnvLine, apiKeyAuthSyncLine, oauthAuthSyncLine, shellQuote(p.OnboardFlags), providerConfigLine,
		shellQuote(p.BridgeURL),
		customEnvPersist,
	)
}

// shellQuote returns a single-quoted shell string safe for embedding in scripts.
// Single quotes cannot appear inside single-quoted strings in bash, so we
// replace them with '"'"'.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// buildOnboardFlags returns the --auth-choice flags for openclaw onboard based
// on the active LLM key (selected > default > first). OpenClaw 2026.9.4
// dropped the "anthropic-api-key" choice; Anthropic keys now use "apiKey".
func buildOnboardFlags(keys []*types.LLMKeyConfig, selectedKeyName, defaultModel string) string {
	active := resolveActiveKey(keys, selectedKeyName)
	if active == nil {
		return `--auth-choice apiKey --anthropic-api-key "${ANTHROPIC_API_KEY:-placeholder}"`
	}
	envVar := active.EnvVarName()
	switch active.Provider {
	case "anthropic":
		return fmt.Sprintf(`--auth-choice apiKey --anthropic-api-key "${%s:-placeholder}"`, envVar)
	case "fireworks":
		return fmt.Sprintf(`--auth-choice fireworks-api-key --fireworks-api-key "${%s:-}"`, envVar)
	case "openai":
		return fmt.Sprintf(`--auth-choice openai-api-key --openai-api-key "${%s:-}"`, envVar)
	case "groq":
		return fmt.Sprintf(`--auth-choice groq-api-key --groq-api-key "${%s:-}"`, envVar)
	case "deepseek":
		return fmt.Sprintf(`--auth-choice deepseek-api-key --deepseek-api-key "${%s:-}"`, envVar)
	case "codex":
		if active.AuthProfile != "" && active.APIKey == "" {
			return `--auth-choice skip`
		}
		return fmt.Sprintf(`--auth-choice openai-api-key --openai-api-key "${%s:-}"`, envVar)
	case "grok":
		if active.AuthProfile != "" && active.APIKey == "" {
			return `--auth-choice skip`
		}
		return fmt.Sprintf(`--auth-choice openai-api-key --openai-api-key "${%s:-}"`, envVar)
	case "ollama":
		model := active.DefaultModel
		if model == "" || !strings.HasPrefix(model, active.Provider+"/") {
			model = defaultModel
		}
		if model == "" || !strings.HasPrefix(model, active.Provider+"/") {
			model = "ollama/qwen2.5-coder:1.5b"
		}
		return fmt.Sprintf(`--auth-choice ollama --custom-base-url "http://ollama:11434" --custom-model-id %s`, shellQuote(stripProviderPrefix(model)))
	default:
		return `--auth-choice apiKey --anthropic-api-key "${ANTHROPIC_API_KEY:-placeholder}"`
	}
}
