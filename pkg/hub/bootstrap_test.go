package hub

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/cliversion"
	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// baseParams returns a minimal valid BootstrapParams for testing.
func baseParams() BootstrapParams {
	return BootstrapParams{
		ClawID:          "test-claw-id-1234",
		ClawName:        "test-claw",
		ClawToken:       "test-token",
		ModelAuthToken:  "test-model-auth-token",
		TemplateName:    "adversarylabs",
		HubURL:          "https://hub.example.com",
		DefaultModel:    "anthropic/claude-sonnet-4-6",
		GatewayPassword: "test-gw-password",
		BridgeURL:       "https://github.com/elasticclaw/elasticclaw/releases/download/v0.0.3/claw-bridge-linux-amd64",
		Nix:             false,
		HubCfg:          &types.HubConfig{},
		GitHubRepos:     nil,
		LLMKeyEnv:       "export ANTHROPIC_API_KEY=\"test-key\"",
		LinearEnv:       "# Linear not configured",
	}
}

// ── Script content tests ──────────────────────────────────────────────────────

func TestBootstrapScript_ContainsBootstrapMode(t *testing.T) {
	// New flow: script downloads bridge and starts it with bootstrap enabled;
	// Node/OpenClaw/gateway steps live inside claw-bridge Go code.
	script := GenerateReplicatedBootstrapScript(baseParams())
	assertContains(t, script, "ELASTICCLAW_BOOTSTRAP=1", "bootstrap env var set")
	assertContains(t, script, `cat > "$HOME/.claw-bridge-supervisor.sh" <<'EOF'`, "writes bootstrap supervisor")
	assertContains(t, script, `nohup "$HOME/.claw-bridge-supervisor.sh" >> "$HOME/claw-bridge.log" 2>&1 </dev/null &`, "supervisor backgrounded in bootstrap mode")
	assertContains(t, script, "ELASTICCLAW_BRIDGE_RESTARTS", "supervisor reports cumulative restart count")
	assertContains(t, script, "total_restarts=0", "supervisor keeps a cumulative counter separate from its retry budget")
	assertContains(t, script, "unset ELASTICCLAW_BOOTSTRAP ELASTICCLAW_BOOTSTRAP_NOTIFY_FILE", "only the first supervised bridge runs bootstrap")
	assertContains(t, script, "#!/bin/bash", "persisted bash-quoted environment is sourced by bash")
	assertContains(t, script, "restarting (attempt $restarts/3)", "supervisor caps restarts")
	supervisorTrap := `trap 'if [ -n "$child" ]; then kill "$child" 2>/dev/null; wait "$child" 2>/dev/null; fi; exit 0' TERM INT`
	assertContains(t, script, supervisorTrap, "supervisor installs guarded exit trap")
	if trapIdx, loopIdx := strings.Index(script, supervisorTrap), strings.Index(script, "while :; do"); trapIdx == -1 || loopIdx == -1 || trapIdx > loopIdx {
		t.Errorf("supervisor trap must be installed before the restart loop (trap at %d, loop at %d)", trapIdx, loopIdx)
	}
	assertNotContains(t, script, "child=$!\n  trap", "trap must not be reinstalled inside the loop after spawning the child")
	assertContains(t, script, "sleep \"$backoff\"", "supervisor backs off restarts")
	assertContains(t, script, "ELASTICCLAW_BOOTSTRAP_NOTIFY_FILE", "bootstrap completion notify file set")
	assertNotContains(t, script, "exec /usr/local/bin/claw-bridge", "bridge must not block SSH session")
	// Node/OpenClaw installs are NOT in the bash script anymore
	assertNotContains(t, script, "nodesource.com", "Node install not in bash script")
	assertNotContains(t, script, "npm install -g openclaw", "openclaw install not in bash script")
}

func TestBootstrapScript_ContainsBridgeURL(t *testing.T) {
	p := baseParams()
	p.BridgeURL = "https://github.com/elasticclaw/elasticclaw/releases/download/v1.2.3/claw-bridge-linux-amd64"
	script := GenerateReplicatedBootstrapScript(p)
	assertContains(t, script, p.BridgeURL, "bridge URL in script")
}

func TestDaytonaBridgeCommands_AreAsyncAndIdempotent(t *testing.T) {
	prep := daytonaPrepareBridgeCommand()
	cmd := daytonaAsyncBridgeCommand("https://hub.example.com", "claw-123", "token-123", "model-auth-123", "NEXT-156", "adversarylabs", "")
	running := daytonaBridgeRunningCommand()

	assertContains(t, prep, "pgrep -x claw-bridge", "detects already running bridge from previous start behavior")
	assertContains(t, prep, "set -e", "prep fails fast instead of masking install errors")
	assertContains(t, prep, "[ ! -s /tmp/claw-bridge ]", "reports missing downloaded bridge before install")
	assertContains(t, prep, "sudo install -m 0755 /tmp/claw-bridge /usr/local/bin/claw-bridge", "installs bridge outside tmp before execution")
	assertContains(t, prep, "claw-bridge installed at /usr/local/bin/claw-bridge is not executable", "reports non-executable install")
	assertContains(t, cmd, "/usr/local/bin/claw-bridge", "runs installed bridge from async session command")
	assertContains(t, cmd, "claw-bridge.pid", "writes pid file for idempotent retries")
	assertContains(t, cmd, "kill -0", "validates existing and newly started process")
	assertContains(t, cmd, "trap", "installs supervisor exit trap")
	assertContains(t, cmd, `rm -f "$PIDFILE"`, "removes supervisor pid file on exit")
	assertContains(t, cmd, "ELASTICCLAW_BRIDGE_RESTARTS", "exports restart count to bridge")
	assertContains(t, cmd, "total_restarts=0", "keeps a cumulative restart count")
	assertContains(t, cmd, "child=$!", "supervisor tracks its bridge child")
	assertContains(t, cmd, "kill \"$child\"", "supervisor forwards termination to its bridge child")
	assertContains(t, cmd, "restart budget exhausted after 3 attempts", "caps rapid restart flapping")
	assertContains(t, cmd, `ELASTICCLAW_CLAW_ID='claw-123'`, "passes claw id to bridge")
	assertContains(t, cmd, `ELASTICCLAW_MODEL_AUTH_TOKEN='model-auth-123'`, "passes per-claw model auth proof")
	assertContains(t, cmd, `ELASTICCLAW_TEMPLATE='adversarylabs'`, "passes workspace identity to bridge")
	assertNotContains(t, cmd, "nohup /tmp/claw-bridge", "does not execute bridge directly from tmp")
	assertNotContains(t, cmd, "setsid", "does not rely on shell detach when Daytona async sessions are available")

	assertContains(t, running, "claw-bridge.pid", "retry guard checks bridge pid file")
	assertContains(t, running, "pgrep -x claw-bridge", "retry guard detects already running bridge")
	assertContains(t, running, "if pgrep -x claw-bridge", "pidfile alone does not mask a crash-looping supervisor")
}

func TestDaytonaAsyncBridgeCommandShellQuotesClawName(t *testing.T) {
	clawName := `$(touch /tmp/elasticclaw-pwned)' "quoted"`
	templateName := `$(touch /tmp/elasticclaw-template-pwned)' "quoted"`
	cmd := daytonaAsyncBridgeCommand("https://hub.example.com", "claw-123", "token-123", "model-auth-123", clawName, templateName, "")

	assertContains(t, cmd, "ELASTICCLAW_CLAW_NAME="+shellQuote(clawName), "shell-quotes command-substitution payload")
	assertNotContains(t, cmd, `ELASTICCLAW_CLAW_NAME="$(touch`, "must not place claw name in shell double quotes")
	assertContains(t, cmd, "ELASTICCLAW_CLAW_NAME='", "claw name assignment must use single-quote wrapping")
	assertContains(t, cmd, "ELASTICCLAW_TEMPLATE="+shellQuote(templateName), "shell-quotes workspace identity")
	assertNotContains(t, cmd, `ELASTICCLAW_TEMPLATE="$(touch`, "must not place workspace identity in shell double quotes")
}

func TestDaytonaOpenClawInstallCommands_AreAsyncAndPollable(t *testing.T) {
	start := daytonaStartOpenClawInstallCommand(cliversion.OpenClawVersion)
	status := daytonaOpenClawInstallStatusCommand()

	check := exec.Command("bash", "-n")
	check.Stdin = strings.NewReader(start)
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("install script syntax: %v: %s", err, out)
	}
	assertContains(t, daytonaAsyncBridgeCommand("hub", "id", "token", "auth", "name", "template", ""), `export PATH="$HOME/.local/bin:`, "bridge uses the user-owned binary")
	assertContains(t, start, "setsid nohup bash -c", "install starts in a detached process")
	assertContains(t, start, "openclaw-install.log", "install writes a log for diagnostics")
	assertContains(t, start, "openclaw-install.status", "install writes a status marker")
	assertContains(t, start, "ci --no-audit --no-fund", "install uses npm ci")
	assertNotContains(t, start, "sudo", "install runs as daytona without sudo")
	assertNotContains(t, start, "--ignore-scripts", "lifecycle scripts remain enabled")
	assertContains(t, start, base64.StdEncoding.EncodeToString(cliversion.OpenClawPackageJSON), "embeds the pinned manifest")
	assertContains(t, start, "gzip -df --", "decompresses the embedded integrity lock")
	if len(start) >= 128*1024 {
		t.Fatalf("install command exceeds Linux argument limit: %d bytes", len(start))
	}
	lockDir := t.TempDir()
	if out, err := exec.Command("bash", "-c", daytonaOpenClawLockCommand(lockDir)).CombinedOutput(); err != nil {
		t.Fatalf("write lock: %v: %s", err, out)
	}
	lock, err := os.ReadFile(filepath.Join(lockDir, "package-lock.json"))
	if err != nil || string(lock) != string(cliversion.OpenClawPackageLock) {
		t.Fatalf("remote lock differs from embedded bytes: %v", err)
	}
	assertContains(t, start, "$(id -un)", "checks the runtime user")
	assertContains(t, start, "openclaw-install-status=started", "start command returns quickly after launching")

	assertContains(t, status, "openclaw-install-status=ok", "status reports completion")
	assertContains(t, status, "openclaw-install-status=pending", "status reports in-progress install")
	assertContains(t, status, "openclaw-install-status=failed", "status reports failed install")
	assertContains(t, status, "tail -n 120", "status includes install diagnostics")
	assertContains(t, status, "[o]penclaw-runtime", "status checks the locked install process")
}

func TestDaytonaInstallModelPluginCommandPinsCodexPlugin(t *testing.T) {
	cmd := daytonaInstallModelPluginCommand("codex")

	assertContains(t, cmd, "plugins info codex --json", "checks for an existing Codex plugin")
	assertContains(t, cmd, "plugins install 'npm:@openclaw/codex@"+cliversion.CodexPluginVersion+"' --pin --force", "installs the pinned Codex plugin from the registry")
	assertContains(t, cmd, base64.StdEncoding.EncodeToString(cliversion.CodexPluginPackageLock), "ships the embedded dependency lock")
	assertContains(t, cmd, daytonaCodexPluginDepsVerifier, "verifies the managed root against the lock")
	for _, forbidden := range []string{"plugins install -l", "deps --repair", "OPENCLAW_EAGER_BUNDLED_PLUGIN_DEPS"} {
		assertNotContains(t, cmd, forbidden, "installs only the registry-owned plugin")
	}
	check := exec.Command("bash", "-n")
	check.Stdin = strings.NewReader(cmd)
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("plugin script syntax: %v: %s", err, out)
	}
	server, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"deps --repair", "OPENCLAW_EAGER_BUNDLED_PLUGIN_DEPS"} {
		assertNotContains(t, string(server), forbidden, "bootstrap does not use removed dependency staging")
	}
	if got := daytonaInstallModelPluginCommand("openai"); got != "" {
		t.Fatalf("OpenAI plugin install command = %q, want empty", got)
	}
}

// writeDaytonaCodexManagedRoot lays out an npm root matching the embedded
// Codex plugin lock, as npm leaves it on a platform without the optional
// binaries. tamper, if set, edits the decoded lock before it is written.
func writeDaytonaCodexManagedRoot(t *testing.T, root string, tamper func(packages map[string]any)) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(cliversion.CodexPluginPackageLock, &doc); err != nil {
		t.Fatal(err)
	}
	packages := doc["packages"].(map[string]any)
	for name, raw := range packages {
		entry := raw.(map[string]any)
		if name == "" || entry["optional"] == true {
			continue
		}
		version, ok := entry["version"].(string)
		if !ok {
			t.Fatalf("embedded Codex plugin lock entry %s has no string version", name)
		}
		dir := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"version":"`+version+`"}`), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if tamper != nil {
		tamper(packages)
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "package-lock.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestDaytonaCodexPluginRegistryInstall(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not in PATH")
	}
	nodePath, err := exec.Command("node", "-p", "process.execPath").Output()
	if err != nil {
		t.Fatal(err)
	}
	pinned := cliversion.CodexPluginVersion
	tamperIntegrity := func(packages map[string]any) {
		packages["node_modules/semver"].(map[string]any)["integrity"] = "sha512-tampered"
	}
	tamperVersion := func(packages map[string]any) { packages["node_modules/zod"].(map[string]any)["version"] = "4.0.0" }
	dropPackage := func(packages map[string]any) { delete(packages, "node_modules/ws") }
	for _, tc := range []struct {
		name, initial, installState, installExit, infoExit string
		flat                                               bool
		tamper                                             func(map[string]any)
		wantInstall, wantError                             bool
		wantOutput                                         string
	}{
		{name: "missing", wantInstall: true},
		{name: "outdated", initial: "2026.1.0 global", wantInstall: true},
		{name: "linked", initial: pinned + " config", wantInstall: true},
		{name: "installed", initial: pinned + " global"},
		{name: "installed flat output", initial: pinned + " global", flat: true},
		{name: "install failure", installExit: "1", wantInstall: true, wantError: true},
		{name: "linked origin after install", installState: pinned + " config", wantInstall: true, wantError: true},
		{name: "wrong version after install", installState: "2026.1.0 global", wantInstall: true, wantError: true},
		{name: "info failure", initial: pinned + " global", infoExit: "1", wantInstall: true, wantError: true},
		{name: "tampered integrity after install", tamper: tamperIntegrity, wantInstall: true, wantError: true, wantOutput: "node_modules/semver locked as"},
		{name: "wrong locked version after install", tamper: tamperVersion, wantInstall: true, wantError: true, wantOutput: "node_modules/zod locked as 4.0.0"},
		{name: "package missing after install", tamper: dropPackage, wantInstall: true, wantError: true, wantOutput: "node_modules/ws missing from"},
		{name: "tampered reused install", initial: pinned + " global", tamper: tamperIntegrity, wantError: true, wantOutput: "node_modules/semver locked as"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(home, "nvm", "current", "bin")
			if err := os.MkdirAll(bin, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(strings.TrimSpace(string(nodePath)), filepath.Join(bin, "node")); err != nil {
				t.Fatal(err)
			}
			write := func(path, content string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(path, []byte(content), mode); err != nil {
					t.Fatal(err)
				}
			}
			writeDaytonaCodexManagedRoot(t, filepath.Join(home, "managed"), tc.tamper)
			if tc.initial != "" {
				write(filepath.Join(home, "plugin-state"), tc.initial+"\n", 0600)
			}
			installState := tc.installState
			if installState == "" {
				installState = pinned + " global"
			}
			or0 := func(v string) string {
				if v == "" {
					return "0"
				}
				return v
			}
			infoFormat := `{"plugin":{"version":"%s","origin":"%s","rootDir":"%s"}}`
			if tc.flat {
				infoFormat = `{"version":"%s","origin":"%s","rootDir":"%s"}`
			}
			write(filepath.Join(bin, "openclaw"), `#!/bin/sh
set -eu
if [ "$*" = "plugins info codex --json" ]; then
  [ `+or0(tc.infoExit)+` = 0 ] && [ -f "$HOME/plugin-state" ] || { echo 'Plugin not found: codex' >&2; exit 1; }
  read -r version origin < "$HOME/plugin-state"
  printf '`+infoFormat+`\n' "$version" "$origin" "$HOME/managed/node_modules/@openclaw/codex"
  exit 0
fi
printf '%s\n' "$*" >> "$HOME/install-args"
[ `+or0(tc.installExit)+` = 0 ] || exit 1
printf '%s\n' '`+installState+`' > "$HOME/plugin-state"
`, 0755)
			script := strings.NewReplacer(
				"/home/daytona", home,
				"/usr/local/share/nvm", filepath.Join(home, "nvm"),
			).Replace(daytonaInstallModelPluginCommand("codex"))
			for i := 0; i < 2; i++ {
				out, err := exec.Command("bash", "-c", script).CombinedOutput()
				if (err != nil) != tc.wantError {
					t.Fatalf("install: %v: %s", err, out)
				}
				if !strings.Contains(string(out), tc.wantOutput) {
					t.Fatalf("install output = %s, want %q", out, tc.wantOutput)
				}
				if tc.wantError {
					break
				}
			}
			args, err := os.ReadFile(filepath.Join(home, "install-args"))
			if !tc.wantInstall {
				if !os.IsNotExist(err) {
					t.Fatalf("installed plugin must skip install: %q, %v", args, err)
				}
				return
			}
			if err != nil || string(args) != "plugins install npm:@openclaw/codex@"+pinned+" --pin --force\n" {
				t.Fatalf("install invocation: %q, %v", args, err)
			}
		})
	}
}

func TestBootstrapScriptExportsSelectedLLMProvider(t *testing.T) {
	p := baseParams()
	p.LLMProvider = "codex"

	script := GenerateReplicatedBootstrapScript(p)

	assertContains(t, script, "export ELASTICCLAW_LLM_PROVIDER='codex'", "exports the selected provider for model plugin setup")
}

func TestBootstrapScript_ConnectorDownloadRetriesWithUserFacingLabel(t *testing.T) {
	script := GenerateReplicatedBootstrapScript(baseParams())
	assertContains(t, script, "CONNECTOR_ATTEMPTS=6", "connector retry count")
	assertContains(t, script, "CONNECTOR_DELAYS=(5 10 20 40 60)", "connector retry backoff")
	assertContains(t, script, "Downloading ElasticClaw connector", "user-facing connector label")
	assertContains(t, script, "Retrying connector download in", "retry status")
	assertContains(t, script, "could not download ElasticClaw connector", "user-facing failure")
	assertNotContains(t, script, "Downloading claw-bridge from", "implementation name hidden from remote output")
}

func TestBootstrapScript_OCIBridgeSrc(t *testing.T) {
	p := baseParams()
	p.BridgeURL = "ttl.sh/marc/claw-bridge:1w"
	script := GenerateReplicatedBootstrapScript(p)
	assertContains(t, script, "oras pull", "oras pull for OCI refs")
	assertContains(t, script, "ttl.sh/marc/claw-bridge:1w", "OCI bridge src")
	// Make sure it's not being treated as an HTTP URL
	if strings.Contains(script, "curl -fsSL \"ttl.sh") {
		t.Error("OCI ref should not be downloaded via curl")
	}
}

func TestBootstrapScript_BridgeEnvVars(t *testing.T) {
	p := baseParams()
	script := GenerateReplicatedBootstrapScript(p)
	assertContains(t, script, `ELASTICCLAW_HUB_URL='https://hub.example.com'`, "hub URL env var")
	assertContains(t, script, `ELASTICCLAW_CLAW_ID='test-claw-id-1234'`, "claw ID env var")
	assertContains(t, script, `ELASTICCLAW_CLAW_TOKEN='test-token'`, "claw token env var")
	assertContains(t, script, `ELASTICCLAW_MODEL_AUTH_TOKEN='test-model-auth-token'`, "per-claw model auth proof")
	assertContains(t, script, `ELASTICCLAW_CLAW_NAME='test-claw'`, "claw name env var")
	assertContains(t, script, `ELASTICCLAW_TEMPLATE='adversarylabs'`, "workspace identity env var")
	assertContains(t, script, `ELASTICCLAW_GATEWAY_PASSWORD='test-gw-password'`, "gateway password env var")
}

func TestBootstrapScript_BridgeEnvFileQuotesValues(t *testing.T) {
	script := GenerateReplicatedBootstrapScript(baseParams())
	assertContains(t, script, `printf 'export ELASTICCLAW_CLAW_NAME=%q\n' "$ELASTICCLAW_CLAW_NAME"`, "claw name quoted in persisted env")
	assertContains(t, script, `printf 'export ELASTICCLAW_TEMPLATE=%q\n' "$ELASTICCLAW_TEMPLATE"`, "workspace identity quoted in persisted env")
	assertContains(t, script, `printf 'export ELASTICCLAW_GATEWAY_PASSWORD=%q\n' "$ELASTICCLAW_GATEWAY_PASSWORD"`, "gateway password quoted in persisted env")
}

func TestBootstrapScript_NixDisabledByDefault(t *testing.T) {
	p := baseParams()
	p.Nix = false
	script := GenerateReplicatedBootstrapScript(p)
	assertContains(t, script, `ELASTICCLAW_NIX='false'`, "Nix disabled flag passed to bridge")
}

func TestBootstrapScript_NixEnabled(t *testing.T) {
	p := baseParams()
	p.Nix = true
	script := GenerateReplicatedBootstrapScript(p)
	assertContains(t, script, `ELASTICCLAW_NIX='true'`, "Nix enabled flag passed to bridge")
	// Nix install itself is now in claw-bridge Go code, not bash
	assertNotContains(t, script, "install.determinate.systems", "Nix URL not in bash script")
}

func TestBootstrapScript_BridgeStartsBeforeCredentialHelper(t *testing.T) {
	// claw-bridge is started before the credential helper section (which is a
	// separate SSH step now, not in the generated script).
	p := baseParams()
	p.HubCfg = &types.HubConfig{
		GitHubApps: []*types.GitHubAppConfig{{AppID: 123}},
		ClawToken:  "test-token",
	}
	p.GitHubRepos = []types.GitHubRepoAccess{{Repo: "owner/repo", Permissions: "write"}}
	script := GenerateReplicatedBootstrapScript(p)

	assertContains(t, script, `nohup "$HOME/.claw-bridge-supervisor.sh" >> "$HOME/claw-bridge.log" 2>&1 </dev/null &`, "bridge supervisor started")
	// Credential helper is NOT in the generated script — it runs as a separate SSH step
	assertNotContains(t, script, "elasticclaw-git-credentials", "cred helper not in bootstrap script")
}

func TestBootstrapScript_NoGitHubWhenNotConfigured(t *testing.T) {
	p := baseParams()
	p.HubCfg = &types.HubConfig{} // no GitHub apps
	p.GitHubRepos = nil
	script := GenerateReplicatedBootstrapScript(p)
	assertNotContains(t, script, "elasticclaw-git-credentials", "no cred helper when no GitHub app")
}

func TestBootstrapScript_LLMKeysInjected(t *testing.T) {
	p := baseParams()
	p.LLMKeyEnv = `export ANTHROPIC_API_KEY="sk-ant-real-key"
export OPENAI_API_KEY="sk-openai-key"`
	script := GenerateReplicatedBootstrapScript(p)
	// LLM keys must appear before starting claw-bridge so they're in the environment
	bridgeIdx := strings.Index(script, "/usr/local/bin/claw-bridge >>")
	if bridgeIdx == -1 {
		t.Fatal("claw-bridge start not found")
	}
	topSection := script[:bridgeIdx]
	assertContains(t, topSection, "ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY before bridge start")
	assertContains(t, topSection, "OPENAI_API_KEY", "OPENAI_API_KEY before bridge start")
}

func TestBootstrapScript_OpenClawAPIKeyAuthSyncInjected(t *testing.T) {
	p := baseParams()
	p.APIKeyAuthSync = buildOpenClawAPIKeyAuthSyncShell(types.LLMKeysList{
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-ant-test", Default: true},
	}, "anthropic-main")

	script := GenerateReplicatedBootstrapScript(p)

	assertContains(t, script, "ELASTICCLAW_API_KEY_AUTH_SYNC", "exports API key auth sync script for claw-bridge")
	assertContains(t, script, "openclaw models auth paste-api-key", "syncs API key through OpenClaw auth CLI")
	assertContains(t, script, "--provider anthropic", "syncs Anthropic provider")
	assertContains(t, script, "--profile-id anthropic:default", "uses stable Anthropic default profile")
	assertNotContains(t, script, "sk-ant-test", "does not embed the API key in the auth sync script")
}

func TestBootstrapScript_OpenClawOAuthAuthSyncInjected(t *testing.T) {
	p := baseParams()
	p.OAuthAuthSync = buildOpenClawOAuthAuthSyncShell(types.LLMKeysList{
		{Name: "grok-main", Provider: "grok", AuthProfile: "grok-oauth", Default: true},
	}, "grok-main")

	script := GenerateReplicatedBootstrapScript(p)
	assertContains(t, script, "ELASTICCLAW_OAUTH_AUTH_SYNC", "exports OAuth auth sync script for claw-bridge")
	assertContains(t, script, "auth_profile_store", "includes SQLite auth-store migration")
}

func TestBootstrapScript_OnboardFlagsShellQuoted(t *testing.T) {
	p := baseParams()
	p.OnboardFlags = buildOnboardFlags(nil, "", p.DefaultModel)
	script := GenerateReplicatedBootstrapScript(p)

	assertContains(t, script, `export ELASTICCLAW_ONBOARD_FLAGS='--auth-choice apiKey --anthropic-api-key "${ANTHROPIC_API_KEY:-placeholder}"'`, "onboard flags shell quoted")
	assertNotContains(t, script, `export ELASTICCLAW_ONBOARD_FLAGS="--auth-choice apiKey --anthropic-api-key "${ANTHROPIC_API_KEY:-placeholder}""`, "onboard flags must not use nested double quotes")
}

func TestBootstrapScript_GatewayPasswordInBridgeEnv(t *testing.T) {
	// Gateway password must appear at top (so it's in env for claw-bridge) and in
	// the persist block (so bridge can restart with it).
	p := baseParams()
	p.GatewayPassword = "super-secret-pw"
	script := GenerateReplicatedBootstrapScript(p)
	// Must appear at top as literal value
	assertContains(t, script, `ELASTICCLAW_GATEWAY_PASSWORD='super-secret-pw'`, "gateway password set at top")
	assertContains(t, script, `export OPENCLAW_GATEWAY_PASSWORD="$ELASTICCLAW_GATEWAY_PASSWORD"`, "openclaw gateway password env set")
	// Must appear in persist block (as variable reference, not literal)
	assertContains(t, script, `printf 'export ELASTICCLAW_GATEWAY_PASSWORD=%q\n' "$ELASTICCLAW_GATEWAY_PASSWORD"`, "gateway password in persist block")
	assertContains(t, script, `printf 'export OPENCLAW_GATEWAY_PASSWORD=%q\n' "$OPENCLAW_GATEWAY_PASSWORD"`, "openclaw gateway password in persist block")
}

func TestBootstrapScript_BridgeEnvFileEscapesValues(t *testing.T) {
	script := GenerateReplicatedBootstrapScript(baseParams())
	start := strings.Index(script, "# Persist env vars")
	if start == -1 {
		t.Fatal("persist env block not found")
	}
	end := strings.Index(script[start:], "chmod 600")
	if end == -1 {
		t.Fatal("persist env block end not found")
	}
	snippet := script[start : start+end]

	home := t.TempDir()
	name := "My Test Claw"
	password := "p@ss $word `cmd` \" quote"
	cmd := exec.Command("bash", "-c", snippet+`
source "$HOME/.claw-bridge.env"
bash -c 'printf "%s\n" "$ELASTICCLAW_CLAW_NAME" "$ELASTICCLAW_GATEWAY_PASSWORD"'
`)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"ELASTICCLAW_HUB_URL=https://hub.example.com",
		"ELASTICCLAW_CLAW_ID=test-claw-id-1234",
		"ELASTICCLAW_CLAW_TOKEN=test-token",
		"ELASTICCLAW_CLAW_NAME="+name,
		"ELASTICCLAW_GATEWAY_PASSWORD="+password,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("source bridge env file: %v\n%s", err, string(out))
	}
	got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	want := []string{name, password}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("sourced values mismatch: got %q, want %q", got, want)
	}
}

func TestBootstrapScript_CustomEnvInjectedAndPersisted(t *testing.T) {
	p := baseParams()
	p.Env = map[string]string{
		"DEPOT_TOKEN":      "secret-value",
		"CUSTOM_VAR":       "hello world",
		"JIRA_API_KEY":     "jira-secret",
		"SHORTCUT_API_KEY": "shortcut-secret",
	}
	script := GenerateReplicatedBootstrapScript(p)
	assertContains(t, script, "export DEPOT_TOKEN='secret-value'", "custom env var exported")
	assertContains(t, script, "export CUSTOM_VAR='hello world'", "custom env var exported")
	assertContains(t, script, "export JIRA_API_KEY='jira-secret'", "Jira integration env exported")
	assertContains(t, script, "export SHORTCUT_API_KEY='shortcut-secret'", "Shortcut integration env exported")
	assertContains(t, script, "printf 'export DEPOT_TOKEN=%q\\n' \"$DEPOT_TOKEN\"", "custom env var persisted")
	assertContains(t, script, "printf 'export CUSTOM_VAR=%q\\n' \"$CUSTOM_VAR\"", "custom env var persisted")
}

func TestBootstrapScript_SkipsBootstrapManagedCustomEnv(t *testing.T) {
	p := baseParams()
	p.Env = map[string]string{
		"ELASTICCLAW_HUB_URL":    "https://wrong.example.com",
		"ELASTICCLAW_CLAW_TOKEN": "wrong-token",
		"CUSTOM_VAR":             "value",
	}
	script := GenerateReplicatedBootstrapScript(p)
	assertNotContains(t, script, "https://wrong.example.com", "custom env must not override hub URL")
	assertNotContains(t, script, "wrong-token", "custom env must not override claw token")
	assertContains(t, script, "export CUSTOM_VAR='value'", "custom env var exported")
}

func TestBootstrapScript_SkipsInvalidEnvVarNames(t *testing.T) {
	p := baseParams()
	p.Env = map[string]string{"DEPOT_TOKEN": "secret", "FOO;rm -rf /": "bad"}
	script := GenerateReplicatedBootstrapScript(p)
	assertContains(t, script, "export DEPOT_TOKEN='secret'", "valid env var exported")
	assertNotContains(t, script, "FOO;rm", "invalid env var name should not appear in script")
}

func TestBootstrapScript_CustomEnvOrderIsDeterministic(t *testing.T) {
	p := baseParams()
	p.Env = map[string]string{"Z_VAR": "last", "A_VAR": "first"}
	script := GenerateReplicatedBootstrapScript(p)
	a := strings.Index(script, "export A_VAR='first'")
	z := strings.Index(script, "export Z_VAR='last'")
	if a == -1 || z == -1 || a >= z {
		t.Fatalf("custom env exports are not sorted: A_VAR index %d, Z_VAR index %d", a, z)
	}
}

func TestBootstrapScript_SetEEnabled(t *testing.T) {
	script := GenerateReplicatedBootstrapScript(baseParams())
	assertContains(t, script, "set -euo pipefail", "script uses set -euo pipefail")
}

func TestBootstrapScript_ShebangPresent(t *testing.T) {
	script := GenerateReplicatedBootstrapScript(baseParams())
	if !strings.HasPrefix(script, "#!/bin/bash") {
		t.Error("script must start with #!/bin/bash")
	}
}

func TestBuildOnboardFlags_OpenAICompatibleProviders(t *testing.T) {
	cases := []struct {
		name       string
		provider   string
		envVar     string
		authChoice string
		flagName   string
	}{
		{
			name:       "openai",
			provider:   "openai",
			envVar:     "OPENAI_API_KEY",
			authChoice: "openai-api-key",
			flagName:   "--openai-api-key",
		},
		{
			name:       "groq",
			provider:   "groq",
			envVar:     "GROQ_API_KEY",
			authChoice: "groq-api-key",
			flagName:   "--groq-api-key",
		},
		{
			name:       "deepseek",
			provider:   "deepseek",
			envVar:     "DEEPSEEK_API_KEY",
			authChoice: "deepseek-api-key",
			flagName:   "--deepseek-api-key",
		},
		{
			name:       "codex",
			provider:   "codex",
			envVar:     "CODEX_API_KEY",
			authChoice: "openai-api-key",
			flagName:   "--openai-api-key",
		},
		{
			name:       "grok",
			provider:   "grok",
			envVar:     "XAI_API_KEY",
			authChoice: "openai-api-key",
			flagName:   "--openai-api-key",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys := []*types.LLMKeyConfig{
				{Name: tc.name + "-key", Provider: tc.provider, APIKey: "test-key", Default: true},
			}
			flags := buildOnboardFlags(keys, "", "")
			assertContains(t, flags, "--auth-choice "+tc.authChoice, "provider auth choice")
			assertContains(t, flags, tc.flagName+` "${`+tc.envVar+`:-}"`, "provider api key flag")
			assertNotContains(t, flags, "anthropic-api-key", "should not fallback to anthropic")
		})
	}
}

func TestBuildOnboardFlagsSkipsBlankExternalKeys(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "openai-empty", Provider: "openai", Default: true},
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-ant-test"},
	}

	flags := buildOnboardFlags(keys, "", "")

	assertContains(t, flags, "--auth-choice apiKey", "uses usable external key")
	assertNotContains(t, flags, "openai-api-key", "does not select blank OpenAI key")
}

func TestBuildOnboardFlagsGrokOAuthSkipsAPIKeyOnboarding(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "grok-main", Provider: "grok", AuthProfile: "grok-oauth", Default: true},
	}

	flags := buildOnboardFlags(keys, "grok-main", "grok/grok-build-0.1")

	if flags != "--auth-choice skip" {
		t.Fatalf("flags = %q, want OAuth bootstrap to skip API-key onboarding", flags)
	}
}

func TestBuildOnboardFlagsCodexOAuthSkipsAPIKeyOnboarding(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "codex-main", Provider: "codex", AuthProfile: "codex-oauth", Default: true},
	}

	flags := buildOnboardFlags(keys, "codex-main", defaultCodexModel)

	if flags != "--auth-choice skip" {
		t.Fatalf("flags = %q, want OAuth bootstrap to skip API-key onboarding", flags)
	}
}

func TestBuildLLMKeyEnvSkipsBlankExternalKeys(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "openai-empty", Provider: "openai", Default: true},
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-ant-test"},
		{Name: "ollama-local", Provider: "ollama"},
	}

	env := buildLLMKeyEnv(keys, "")

	assertContains(t, env, "ANTHROPIC_API_KEY", "exports usable external key")
	assertContains(t, env, "OLLAMA_API_KEY", "exports blank Ollama key because Ollama auth does not require an API key")
	assertNotContains(t, env, "OPENAI_API_KEY", "does not export blank OpenAI key")
}

func TestBuildOpenClawAPIKeyAuthSyncShellUsesAnthropicPasteAPIKey(t *testing.T) {
	shell := buildOpenClawAPIKeyAuthSyncShell(types.LLMKeysList{
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-ant-test", Default: true},
	}, "anthropic-main")

	assertContains(t, shell, "ANTHROPIC_API_KEY", "reads exported Anthropic key")
	assertContains(t, shell, "openclaw models auth paste-api-key", "uses OpenClaw to persist the auth store")
	assertContains(t, shell, "--provider anthropic", "writes Anthropic auth")
	assertContains(t, shell, "--profile-id anthropic:default", "uses the existing default profile id")
	assertNotContains(t, shell, "sk-ant-test", "does not inline the secret value")
}

func TestBuildOpenClawAPIKeyAuthSyncShellStripsLegacyAnthropicProfiles(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}
	shell := buildOpenClawAPIKeyAuthSyncShell(types.LLMKeysList{
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-ant-test", Default: true},
	}, "anthropic-main")

	run := func(t *testing.T, legacy map[string]any) string {
		t.Helper()
		home := t.TempDir()
		bin := filepath.Join(home, "bin")
		authPath := filepath.Join(home, ".openclaw", "agents", "main", "agent", "auth-profiles.json")
		for _, dir := range []string{bin, filepath.Dir(authPath)} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", dir, err)
			}
		}
		// Stand-in for the OpenClaw CLI: records that the key was pasted.
		fake := "#!/bin/sh\ncat > \"$HOME/pasted\"\n"
		if err := os.WriteFile(filepath.Join(bin, "openclaw"), []byte(fake), 0o755); err != nil {
			t.Fatalf("write fake openclaw: %v", err)
		}
		data, _ := json.Marshal(legacy)
		if err := os.WriteFile(authPath, data, 0o600); err != nil {
			t.Fatalf("write legacy auth: %v", err)
		}
		cmd := exec.Command("bash", "-c", shell)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"), "ANTHROPIC_API_KEY=sk-ant-test")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("run auth sync shell: %v\n%s", err, out)
		}
		if pasted, _ := os.ReadFile(filepath.Join(home, "pasted")); strings.TrimSpace(string(pasted)) != "sk-ant-test" {
			t.Fatalf("key was not pasted into OpenClaw: %q", pasted)
		}
		remaining, err := os.ReadFile(authPath)
		if os.IsNotExist(err) {
			return ""
		}
		if err != nil {
			t.Fatalf("read legacy auth: %v", err)
		}
		return string(remaining)
	}

	anthropic := map[string]any{"provider": "anthropic", "type": "api_key", "key": "sk-ant-old"}
	t.Run("removes file when only Anthropic remains", func(t *testing.T) {
		got := run(t, map[string]any{
			"profiles": map[string]any{"anthropic:default": anthropic},
			"order":    map[string]any{"anthropic": []string{"anthropic:default"}},
		})
		if got != "" {
			t.Fatalf("legacy auth file kept: %s", got)
		}
	})
	t.Run("keeps other providers", func(t *testing.T) {
		got := run(t, map[string]any{
			"profiles": map[string]any{
				"anthropic:default": anthropic,
				"xai:default":       map[string]any{"provider": "xai", "type": "oauth"},
			},
			"order": map[string]any{"anthropic": []string{"anthropic:default"}},
		})
		if strings.Contains(got, "anthropic") || !strings.Contains(got, "xai:default") {
			t.Fatalf("unexpected legacy auth after sync: %s", got)
		}
	})
}

func TestBuildOpenClawAPIKeyAuthSyncShellSkipsNonAnthropicKeys(t *testing.T) {
	shell := buildOpenClawAPIKeyAuthSyncShell(types.LLMKeysList{
		{Name: "openai-main", Provider: "openai", APIKey: "sk-openai-test", Default: true},
	}, "openai-main")

	if shell != "" {
		t.Fatalf("expected no auth sync shell for non-Anthropic key, got %q", shell)
	}
}

func TestBuildOpenClawOAuthAuthSyncShellMigratesGrokIntoSQLite(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not in PATH")
	}
	if out, err := exec.Command("node", "-e", `require('node:sqlite')`).CombinedOutput(); err != nil {
		t.Skipf("node:sqlite unavailable: %v: %s", err, out)
	}

	shell := buildOpenClawOAuthAuthSyncShell(types.LLMKeysList{
		{Name: "grok-main", Provider: "grok", AuthProfile: "grok-oauth", Default: true},
	}, "grok-main")
	assertContains(t, shell, "auth_profile_store", "writes OpenClaw SQLite auth store")
	assertContains(t, shell, "models auth paste-token --provider xai", "lets OpenClaw initialize its SQLite schema")
	assertContains(t, shell, `auth.profiles["xai:default"]`, "sets xAI profile metadata")
	assertContains(t, shell, `"mode":"oauth"`, "marks migrated profile as OAuth")
	if strings.Contains(shell, "doctor --fix") {
		t.Fatalf("OAuth sync must not run broad OpenClaw repairs:\n%s", shell)
	}

	home := t.TempDir()
	grokDir := filepath.Join(home, ".grok")
	if err := os.MkdirAll(grokDir, 0700); err != nil {
		t.Fatalf("create Grok auth dir: %v", err)
	}
	grokAuth := `{"https://auth.x.ai::client":{"key":"access-token","refresh_token":"refresh-token","expires_at":"2030-01-02T03:04:05Z"}}`
	if err := os.WriteFile(filepath.Join(grokDir, "auth.json"), []byte(grokAuth), 0600); err != nil {
		t.Fatalf("write Grok auth: %v", err)
	}

	agentDir := filepath.Join(home, ".openclaw", "agents", "main", "agent")
	if err := os.MkdirAll(agentDir, 0700); err != nil {
		t.Fatalf("create OpenClaw agent dir: %v", err)
	}
	dbPath := filepath.Join(agentDir, "openclaw-agent.sqlite")
	existingStore := `{"version":1,"profiles":{"anthropic:default":{"type":"api_key","provider":"anthropic","key":"keep-me"}}}`
	setup := exec.Command("node", "-e", `
const { DatabaseSync } = require('node:sqlite');
const db = new DatabaseSync(process.argv[1]);
db.exec('CREATE TABLE auth_profile_store (store_key TEXT NOT NULL PRIMARY KEY, store_json TEXT NOT NULL, updated_at INTEGER NOT NULL)');
db.prepare('INSERT INTO auth_profile_store (store_key, store_json, updated_at) VALUES (?, ?, ?)').run('primary', process.argv[2], Date.now());
db.close();
`, dbPath, existingStore)
	setup.Env = append(os.Environ(), "NODE_NO_WARNINGS=1")
	if out, err := setup.CombinedOutput(); err != nil {
		t.Fatalf("create SQLite auth fixture: %v\n%s", err, out)
	}

	fakeBin := t.TempDir()
	fakeOpenClaw := filepath.Join(fakeBin, "openclaw")
	invocationsPath := filepath.Join(home, "openclaw-invocations")
	fakeOpenClawScript := `#!/bin/sh
# Consume stdin like the real openclaw does; exiting with the pipe unread
# lets the writer die with SIGPIPE under pipefail.
cat >/dev/null
printf '%s\n' "$*" >> "$OPENCLAW_INVOCATIONS"
if [ "$*" = "models auth list --provider xai --json" ]; then
  printf '%s\n' '{"profiles":[{"id":"xai:default","type":"oauth"}]}'
fi
`
	if err := os.WriteFile(fakeOpenClaw, []byte(fakeOpenClawScript), 0755); err != nil {
		t.Fatalf("write fake openclaw: %v", err)
	}
	testEnv := append(os.Environ(),
		"HOME="+home,
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"NODE_NO_WARNINGS=1",
		"OPENCLAW_INVOCATIONS="+invocationsPath,
	)
	cmd := exec.Command("bash", "-c", shell)
	cmd.Env = testEnv
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run OAuth auth sync: %v\n%s", err, out)
	}
	invocations, err := os.ReadFile(invocationsPath)
	if err != nil {
		t.Fatalf("read fake OpenClaw invocations: %v", err)
	}
	invocationLog := string(invocations)
	assertContains(t, invocationLog, "models auth paste-token --provider xai --profile-id xai:default --expires-in 1m", "initializes the xAI auth profile")
	assertContains(t, invocationLog, `config set auth.profiles["xai:default"] {"provider":"xai","mode":"oauth"} --strict-json`, "configures xAI OAuth metadata")
	assertContains(t, invocationLog, "models auth list --provider xai --json", "verifies the migrated xAI profile")

	read := exec.Command("node", "-e", `
const { DatabaseSync } = require('node:sqlite');
const db = new DatabaseSync(process.argv[1], { readOnly: true });
console.log(db.prepare("SELECT store_json FROM auth_profile_store WHERE store_key = 'primary'").get().store_json);
db.close();
`, dbPath)
	read.Env = append(os.Environ(), "NODE_NO_WARNINGS=1")
	out, err := read.Output()
	if err != nil {
		t.Fatalf("read SQLite auth store: %v", err)
	}
	var store struct {
		Profiles map[string]struct {
			Type     string `json:"type"`
			Provider string `json:"provider"`
			Access   string `json:"access"`
			Refresh  string `json:"refresh"`
			Expires  int64  `json:"expires"`
			Key      string `json:"key"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(out, &store); err != nil {
		t.Fatalf("parse SQLite auth store: %v\n%s", err, out)
	}
	xai := store.Profiles["xai:default"]
	if xai.Type != "oauth" || xai.Provider != "xai" || xai.Access != "access-token" || xai.Refresh != "elasticclaw-managed" || xai.Expires != 1893553445000 {
		t.Fatalf("unexpected migrated xAI auth: %#v", xai)
	}
	if got := store.Profiles["anthropic:default"].Key; got != "keep-me" {
		t.Fatalf("existing auth profile was not preserved: key=%q", got)
	}

	invalidGrokAuth := `{"https://auth.x.ai::client":{"key":"access-token","refresh_token":"refresh-token"}}`
	if err := os.WriteFile(filepath.Join(grokDir, "auth.json"), []byte(invalidGrokAuth), 0600); err != nil {
		t.Fatalf("write invalid Grok auth: %v", err)
	}
	invalidCmd := exec.Command("bash", "-c", shell)
	invalidCmd.Env = testEnv
	invalidOut, err := invalidCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("OAuth auth sync unexpectedly accepted a missing expiry:\n%s", invalidOut)
	}
	assertContains(t, string(invalidOut), "missing a valid expires_at timestamp", "fails closed on invalid OAuth expiry")
}

func TestBuildOpenClawOAuthAuthSyncShellDiscoversCodexOAuth(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not in PATH")
	}

	shell := buildOpenClawOAuthAuthSyncShell(types.LLMKeysList{
		{Name: "codex-main", Provider: "codex", AuthProfile: "codex-oauth", Default: true},
	}, "codex-main")
	assertContains(t, shell, "models auth list --provider openai --json", "discovers Codex OAuth through OpenClaw")
	assertContains(t, shell, `auth.profiles["openai:default"]`, "sets canonical OpenAI profile metadata")
	assertNotContains(t, shell, "auth_profile_store", "does not manipulate the OpenClaw auth database directly")

	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0700); err != nil {
		t.Fatalf("create Codex auth dir: %v", err)
	}
	codexAuth := `{"auth_mode":"chatgpt","tokens":{"access_token":"access-token","refresh_token":"refresh-token"}}`
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(codexAuth), 0600); err != nil {
		t.Fatalf("write Codex auth: %v", err)
	}

	fakeBin := t.TempDir()
	fakeOpenClaw := filepath.Join(fakeBin, "openclaw")
	invocationsPath := filepath.Join(home, "openclaw-invocations")
	fakeOpenClawScript := `#!/bin/sh
printf '%s\n' "$*" >> "$OPENCLAW_INVOCATIONS"
if [ "$*" = "models auth list --provider openai --json" ]; then
  printf '%s\n' '{"profiles":[{"id":"openai:default","type":"oauth"}]}'
fi
`
	if err := os.WriteFile(fakeOpenClaw, []byte(fakeOpenClawScript), 0755); err != nil {
		t.Fatalf("write fake openclaw: %v", err)
	}
	cmd := exec.Command("bash", "-c", shell)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"OPENCLAW_INVOCATIONS="+invocationsPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run Codex OAuth auth sync: %v\n%s", err, out)
	}
	invocations, err := os.ReadFile(invocationsPath)
	if err != nil {
		t.Fatalf("read fake OpenClaw invocations: %v", err)
	}
	invocationLog := string(invocations)
	assertContains(t, invocationLog, "models auth list --provider openai --json", "verifies the discovered profile")
	assertContains(t, invocationLog, `config set auth.profiles["openai:default"] {"provider":"openai","mode":"oauth"} --strict-json`, "configures profile metadata")
}

func TestBuildOpenClawOAuthAuthSyncShellRejectsIncompleteCodexOAuth(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not in PATH")
	}

	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0700); err != nil {
		t.Fatalf("create Codex auth dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"tokens":{"access_token":"access-token"}}`), 0600); err != nil {
		t.Fatalf("write Codex auth: %v", err)
	}

	shell := buildOpenClawOAuthAuthSyncShell(types.LLMKeysList{
		{Name: "codex-main", Provider: "codex", AuthProfile: "codex-oauth", Default: true},
	}, "codex-main")
	cmd := exec.Command("bash", "-c", shell)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected incomplete Codex OAuth credential to fail, output: %s", out)
	}
	assertContains(t, string(out), "missing access or refresh token", "reports incomplete restored credential")
}

func TestBuildOpenClawOAuthAuthSyncShellSkipsNonOAuthKeys(t *testing.T) {
	tests := []types.LLMKeysList{
		{{Name: "grok-api", Provider: "grok", APIKey: "xai-test", Default: true}},
		{{Name: "codex-api", Provider: "codex", APIKey: "sk-test", Default: true}},
		{{Name: "anthropic", Provider: "anthropic", APIKey: "sk-ant-test", Default: true}},
	}
	for _, keys := range tests {
		if shell := buildOpenClawOAuthAuthSyncShell(keys, keys[0].Name); shell != "" {
			t.Fatalf("unexpected OAuth sync for %#v:\n%s", keys[0], shell)
		}
	}
}

func TestBuildModelAuthEnvUsesSelectedProfile(t *testing.T) {
	cfg := &types.HubConfig{
		LLMKeys: types.LLMKeysList{
			{Name: "codex-main", Provider: "codex", AuthProfile: "codex-profile", Default: true},
		},
		ModelAuthProfiles: []*types.ModelAuthProfileConfig{
			{Name: "codex-profile", Provider: "codex", AuthState: "encoded-state"},
		},
	}

	env := buildModelAuthEnv(cfg, "codex-main")

	assertContains(t, env, "ELASTICCLAW_MODEL_AUTH_PROVIDER=\"codex\"", "exports auth provider")
	assertContains(t, env, "ELASTICCLAW_MODEL_AUTH_STATE=\"encoded-state\"", "exports auth state")
}

func TestBuildModelAuthRestoreShellRejectsParentDirectory(t *testing.T) {
	shell := buildModelAuthRestoreShell("export ELASTICCLAW_MODEL_AUTH_STATE=\"encoded-state\"\n")

	assertContains(t, shell, "clean == '..'", "rejects exact parent directory path")
	assertContains(t, shell, "clean.startswith('../')", "rejects nested parent directory path")
}

func TestBuildModelAuthRestoreShellMigratesGrokOAuthToOpenClaw(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}

	grokAuth := `{"stale":{"key":"stale-token"},"https://auth.x.ai::client":{"key":"access-token","refresh_token":"refresh-token","expires_at":"2030-01-02T03:04:05Z","email":"dev@example.com","user_id":"user-123","oidc_issuer":"https://auth.x.ai/"}}`
	bundle, err := json.Marshal(map[string]any{
		"files": map[string]string{
			".grok/auth.json": base64.StdEncoding.EncodeToString([]byte(grokAuth)),
		},
	})
	if err != nil {
		t.Fatalf("marshal auth bundle: %v", err)
	}
	state := base64.StdEncoding.EncodeToString(bundle)
	modelAuthEnv := "export ELASTICCLAW_MODEL_AUTH_PROVIDER=\"grok\"\nexport ELASTICCLAW_MODEL_AUTH_STATE=\"" + state + "\"\n"
	shell := buildModelAuthRestoreShell(modelAuthEnv)

	home := t.TempDir()
	cmd := exec.Command("bash", "-c", shell)
	cmd.Env = append(os.Environ(), "HOME="+home)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run auth restore shell: %v\n%s", err, string(out))
	}

	authPath := filepath.Join(home, ".openclaw", "agents", "main", "agent", "auth-profiles.json")
	authData, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatalf("read OpenClaw auth profile: %v", err)
	}
	var auth struct {
		Version  int `json:"version"`
		Profiles map[string]struct {
			Type      string `json:"type"`
			Provider  string `json:"provider"`
			Access    string `json:"access"`
			Refresh   string `json:"refresh"`
			Expires   int64  `json:"expires"`
			Email     string `json:"email"`
			AccountID string `json:"accountId"`
			Issuer    string `json:"issuer"`
			Endpoint  string `json:"tokenEndpoint"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(authData, &auth); err != nil {
		t.Fatalf("parse OpenClaw auth profile: %v", err)
	}
	credential := auth.Profiles["xai:default"]
	if auth.Version != 1 || credential.Type != "oauth" || credential.Provider != "xai" {
		t.Fatalf("unexpected OpenClaw auth profile: %#v", auth)
	}
	if credential.Access != "access-token" || credential.Refresh != "refresh-token" {
		t.Fatalf("OAuth tokens were not migrated: %#v", credential)
	}
	if credential.Expires != 1893553445000 || credential.Email != "dev@example.com" || credential.AccountID != "user-123" {
		t.Fatalf("OAuth metadata was not migrated: %#v", credential)
	}
	if credential.Issuer != "https://auth.x.ai" || credential.Endpoint != "https://auth.x.ai/oauth2/token" {
		t.Fatalf("OAuth issuer URLs were not normalized: %#v", credential)
	}
}

func TestResolveModelAndLLMKeyReplacesUnusableSelectedKey(t *testing.T) {
	hubCfg := &types.HubConfig{
		LLMKeys: types.LLMKeysList{
			{Name: "openai-empty", Provider: "openai", Default: true},
			{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-ant-test"},
		},
	}

	model, llmKey := resolveModelAndLLMKey(hubCfg, "openai-empty", "")

	if model != "anthropic/claude-sonnet-4-6" || llmKey != "anthropic-main" {
		t.Fatalf("model/llm_key = %q/%q, want anthropic fallback", model, llmKey)
	}
}

func TestBuildOnboardFlags_OllamaUsesNativeBaseURLAndModelID(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "ollama-main", Provider: "ollama", Default: true},
	}

	flags := buildOnboardFlags(keys, "", "ollama/qwen2.5-coder:7b")

	assertContains(t, flags, "--auth-choice ollama", "ollama auth choice")
	assertContains(t, flags, `--custom-base-url "http://ollama:11434"`, "ollama native base URL")
	assertContains(t, flags, `--custom-model-id 'qwen2.5-coder:7b'`, "ollama model id without provider prefix")
	assertNotContains(t, flags, "/v1", "OpenClaw Ollama base URL must use native API, not OpenAI-compatible path")
}

func TestBuildOnboardFlags_OllamaPrefersKeyDefaultModel(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "ollama-main", Provider: "ollama", Default: true, DefaultModel: "ollama/llama3.2:3b"},
	}

	flags := buildOnboardFlags(keys, "", "ollama/qwen2.5-coder:7b")

	assertContains(t, flags, `--custom-model-id 'llama3.2:3b'`, "ollama key default model")
}

func TestBuildOpenClawProviderConfig_DoesNotWriteLegacyProviderCatalog(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "openai-main", Provider: "openai", Default: true},
		{Name: "fireworks-main", Provider: "fireworks"},
		{Name: "groq-main", Provider: "groq"},
		{Name: "deepseek-main", Provider: "deepseek"},
		{Name: "codex-main", Provider: "codex"},
	}

	snippet := buildOpenClawProviderConfig(keys, "openai-main")

	assertContains(t, snippet, "agent_defaults['model'] = model", "still sets default model")
	assertContains(t, snippet, "config.pop('models', None)", "removes legacy top-level models catalog")
	assertNotContains(t, snippet, "providers.update", "does not write legacy provider catalog")
	assertNotContains(t, snippet, "'fireworks': {", "does not write fireworks provider entry")
	assertNotContains(t, snippet, "'openai': {", "does not write openai provider entry")
}

func TestBuildOpenClawProviderConfig_ConfiguresOllamaProviderBaseURL(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "ollama-main", Provider: "ollama", Default: true},
	}

	snippet := buildOpenClawProviderConfig(keys, "ollama-main")

	assertContains(t, snippet, "if model.startswith('ollama/'):", "only configures Ollama when selected model is Ollama")
	assertContains(t, snippet, "agent_defaults.setdefault('experimental', {})['localModelLean'] = True", "uses lean mode for weak local dev models")
	assertContains(t, snippet, "'baseUrl': 'http://ollama:11434'", "uses Compose Ollama service URL")
	assertContains(t, snippet, "'apiKey': 'OLLAMA_API_KEY'", "keeps Ollama API key env reference")
	assertNotContains(t, snippet, "timeoutSeconds", "does not override OpenClaw's default Ollama timeout")
	assertContains(t, snippet, "'contextWindow': 32768", "keeps OpenClaw local model prompt budget within Docker Ollama limits")
	assertContains(t, snippet, "'maxTokens': 1024", "keeps local dev generation bounded")
	assertContains(t, snippet, "'params': {'num_ctx': 32768, 'thinking': False, 'keep_alive': '15m'}", "sets native Ollama runtime context explicitly")
	assertContains(t, snippet, "'compat': {'supportsTools': True, 'supportsUsageInStreaming': True}", "keeps tool support while lean mode reduces local model prompt pressure")
	assertContains(t, snippet, "providers['ollama']", "writes only the built-in Ollama provider config")
	assertNotContains(t, snippet, "'ollama-cloud'", "does not rewrite Ollama Cloud")
}

func TestBuildOpenClawProviderConfig_ConfiguresGrokProvider(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "grok-main", Provider: "grok", Default: true},
	}

	snippet := buildOpenClawProviderConfig(keys, "grok-main")

	assertContains(t, snippet, "if model.startswith('grok/'):", "only configures Grok when selected model is Grok")
	assertContains(t, snippet, "'baseUrl': 'https://api.x.ai/v1'", "uses xAI OpenAI-compatible base URL")
	assertContains(t, snippet, "'apiKey': 'XAI_API_KEY'", "uses Grok API key env var")
	assertContains(t, snippet, "providers['grok']", "writes Grok provider config")
}

// A reasoning model's maxTokens covers reasoning plus the answer. At 8192,
// fireworks glm-5p3 spent the whole budget reasoning and never called a tool.
func TestBuildOpenClawProviderConfig_ReasoningModelsGetRoomToAnswer(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}

	for _, tc := range []struct {
		key      *types.LLMKeyConfig
		model    string
		provider string
	}{
		{&types.LLMKeyConfig{Name: "fireworks-main", Provider: "fireworks", Default: true}, "fireworks/accounts/fireworks/models/glm-5p3", "fireworks"},
		{&types.LLMKeyConfig{Name: "grok-main", Provider: "grok", Default: true}, "grok/grok-build-0.1", "grok"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			snippet := buildOpenClawProviderConfig([]*types.LLMKeyConfig{tc.key}, tc.key.Name)
			home := t.TempDir()
			cmd := exec.Command("bash", "-c", snippet)
			cmd.Env = append(os.Environ(), "HOME="+home, "OPENCLAW_DEFAULT_MODEL="+tc.model)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("run config snippet: %v\n%s", err, string(out))
			}
			data, err := os.ReadFile(filepath.Join(home, ".openclaw", "openclaw.json"))
			if err != nil {
				t.Fatalf("read patched config: %v", err)
			}
			var config struct {
				Models struct {
					Providers map[string]struct {
						Models []struct {
							Reasoning     bool `json:"reasoning"`
							ContextWindow int  `json:"contextWindow"`
							MaxTokens     int  `json:"maxTokens"`
						} `json:"models"`
					} `json:"providers"`
				} `json:"models"`
			}
			if err := json.Unmarshal(data, &config); err != nil {
				t.Fatalf("parse patched config: %v", err)
			}
			models := config.Models.Providers[tc.provider].Models
			if len(models) != 1 {
				t.Fatalf("%s provider models = %#v", tc.provider, models)
			}
			m := models[0]
			if !m.Reasoning || m.MaxTokens != 32768 || m.ContextWindow != 256000 {
				t.Fatalf("%s model = %+v, want reasoning with maxTokens 32768 in a 256000 window", tc.provider, m)
			}
		})
	}
}

func TestBuildOpenClawProviderConfig_UsesNativeXAIForGrokOAuth(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}

	keys := []*types.LLMKeyConfig{
		{Name: "grok-main", Provider: "grok", AuthProfile: "grok-oauth", Default: true},
	}
	snippet := buildOpenClawProviderConfig(keys, "grok-main")
	home := t.TempDir()
	cmd := exec.Command("bash", "-c", snippet)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"OPENCLAW_DEFAULT_MODEL=grok/grok-build-0.1",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run config snippet: %v\n%s", err, string(out))
	}

	configData, err := os.ReadFile(filepath.Join(home, ".openclaw", "openclaw.json"))
	if err != nil {
		t.Fatalf("read patched config: %v", err)
	}
	var config map[string]any
	if err := json.Unmarshal(configData, &config); err != nil {
		t.Fatalf("parse patched config: %v", err)
	}
	agents := config["agents"].(map[string]any)
	defaults := agents["defaults"].(map[string]any)
	if defaults["model"] != "xai/grok-build-0.1" {
		t.Fatalf("default model = %#v, want native xAI model", defaults["model"])
	}
	if models, ok := config["models"].(map[string]any); ok {
		if providers, ok := models["providers"].(map[string]any); ok {
			if _, ok := providers["grok"]; ok {
				t.Fatalf("OAuth config retained legacy Grok API-key provider: %#v", providers)
			}
		}
	}
}

func TestBuildOpenClawProviderConfig_UsesCodexRuntimeAndMediumThinking(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}

	keys := []*types.LLMKeyConfig{
		{Name: "codex-main", Provider: "codex", AuthProfile: "codex-oauth", Default: true},
	}
	snippet := buildOpenClawProviderConfig(keys, "codex-main")
	home := t.TempDir()
	cmd := exec.Command("bash", "-c", snippet)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"OPENCLAW_DEFAULT_MODEL=codex/gpt-5.6-sol",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run config snippet: %v\n%s", err, out)
	}

	configData, err := os.ReadFile(filepath.Join(home, ".openclaw", "openclaw.json"))
	if err != nil {
		t.Fatalf("read patched config: %v", err)
	}
	var config map[string]any
	if err := json.Unmarshal(configData, &config); err != nil {
		t.Fatalf("parse patched config: %v", err)
	}
	agents := config["agents"].(map[string]any)
	defaults := agents["defaults"].(map[string]any)
	if defaults["model"] != defaultCodexModel {
		t.Fatalf("default model = %#v, want %q", defaults["model"], defaultCodexModel)
	}
	if defaults["thinkingDefault"] != "medium" {
		t.Fatalf("thinking default = %#v, want medium", defaults["thinkingDefault"])
	}
	models := defaults["models"].(map[string]any)
	modelConfig := models[defaultCodexModel].(map[string]any)
	runtime := modelConfig["agentRuntime"].(map[string]any)
	if runtime["id"] != "codex" {
		t.Fatalf("Codex runtime = %#v, want codex", runtime["id"])
	}
	plugins := config["plugins"].(map[string]any)
	entries := plugins["entries"].(map[string]any)
	codexPlugin := entries["codex"].(map[string]any)
	if codexPlugin["enabled"] != true {
		t.Fatalf("Codex plugin enabled = %#v, want true", codexPlugin["enabled"])
	}
}

func TestBuildOpenClawProviderConfig_KeepsOpenAIAPIKeysOnOpenClawRuntime(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}

	keys := []*types.LLMKeyConfig{
		{Name: "openai-main", Provider: "openai", APIKey: "sk-test", Default: true},
	}
	snippet := buildOpenClawProviderConfig(keys, "openai-main")
	home := t.TempDir()
	cmd := exec.Command("bash", "-c", snippet)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"OPENCLAW_DEFAULT_MODEL=openai/gpt-5.5",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run config snippet: %v\n%s", err, out)
	}

	configData, err := os.ReadFile(filepath.Join(home, ".openclaw", "openclaw.json"))
	if err != nil {
		t.Fatalf("read patched config: %v", err)
	}
	var config map[string]any
	if err := json.Unmarshal(configData, &config); err != nil {
		t.Fatalf("parse patched config: %v", err)
	}
	agents := config["agents"].(map[string]any)
	defaults := agents["defaults"].(map[string]any)
	models := defaults["models"].(map[string]any)
	modelConfig := models["openai/gpt-5.5"].(map[string]any)
	runtime := modelConfig["agentRuntime"].(map[string]any)
	if runtime["id"] != "openclaw" {
		t.Fatalf("OpenAI runtime = %#v, want openclaw", runtime["id"])
	}
}

func TestBuildOpenClawProviderConfig_DoesNotOverrideAnthropicModels(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "anthropic-main", Provider: "anthropic", Default: true},
	}

	snippet := buildOpenClawProviderConfig(keys, "anthropic-main")

	assertContains(t, snippet, "agent_defaults['model'] = model", "still sets default model")
	assertNotContains(t, snippet, "auth-profiles.json", "leaves credentials to the API key auth sync")
	assertContains(t, snippet, "config['gateway']['remote'] = {'password': gw_password}", "sets gateway remote password for local clients")
	assertNotContains(t, snippet, "'anthropic': {", "does not replace OpenClaw's bundled Anthropic provider config")
	assertNotContains(t, snippet, "config['models'] =", "does not replace the models section")
	assertNotContains(t, snippet, "providers.update", "does not add an empty providers patch for Anthropic-only config")
}

func TestBuildOpenClawProviderConfig_NoKeysStillPatchesDefaultModel(t *testing.T) {
	snippet := buildOpenClawProviderConfig(nil, "")

	assertContains(t, snippet, "agent_defaults['model'] = model", "still sets default model")
	assertContains(t, snippet, "config['gateway']['remote'] = {'password': gw_password}", "sets gateway remote password")
	assertNotContains(t, snippet, "providers.update", "does not add provider config without keys")
}

func TestBuildOpenClawProviderConfig_ConfiguresAnthropicWithoutProviderCatalog(t *testing.T) {
	keys := []*types.LLMKeyConfig{
		{Name: "anthropic-main", Provider: "anthropic", Default: true},
		{Name: "groq-main", Provider: "groq"},
	}

	snippet := buildOpenClawProviderConfig(keys, "anthropic-main")

	assertNotContains(t, snippet, "auth-profiles.json", "does not write legacy Anthropic auth")
	assertNotContains(t, snippet, "providers.update({", "does not write legacy provider config")
	assertNotContains(t, snippet, "'groq': {", "does not add custom provider")
	assertNotContains(t, snippet, "'anthropic': {", "does not add Anthropic custom provider")
}

func TestBuildOpenClawProviderConfig_RemovesInvalidModelsCatalogAndStaleK2P5Alias(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}

	keys := []*types.LLMKeyConfig{
		{Name: "fireworks-main", Provider: "fireworks", Default: true},
	}

	snippet := buildOpenClawProviderConfig(keys, "custom-main")

	home := t.TempDir()
	configDir := filepath.Join(home, ".openclaw")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	configPath := filepath.Join(configDir, "openclaw.json")
	initialConfig := map[string]interface{}{
		"agents": map[string]interface{}{
			"defaults": map[string]interface{}{
				"models": map[string]interface{}{
					"fireworks/accounts/fireworks/routers/kimi-k2p5-turbo": map[string]interface{}{"alias": "Kimi K2.5 Turbo"},
					"fireworks/accounts/fireworks/models/kimi-k2p6":        map[string]interface{}{"alias": "Kimi K2.6"},
				},
			},
		},
		"models": map[string]interface{}{
			"mode": "merge",
			"providers": map[string]interface{}{
				"fireworks": map[string]interface{}{"apiKey": "fw-test"},
			},
			"routers": map[string]interface{}{
				"fireworks": map[string]interface{}{"stale": true},
			},
		},
	}
	data, _ := json.Marshal(initialConfig)
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cmd := exec.Command("bash", "-c", snippet)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"OPENCLAW_DEFAULT_MODEL="+defaultFireworksModel,
		keys[0].EnvVarName()+"=fw-test",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run config snippet: %v\n%s", err, string(out))
	}

	var patched map[string]interface{}
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read patched config: %v", err)
	}
	if err := json.Unmarshal(configData, &patched); err != nil {
		t.Fatalf("parse patched config: %v", err)
	}
	// The legacy top-level catalog (routers, stale provider entries) is
	// removed and, because the default model is fireworks, replaced with the
	// OpenClaw 2026.9.x-compatible custom provider entry.
	models, hasModels := patched["models"].(map[string]interface{})
	if !hasModels {
		t.Fatalf("fireworks custom provider catalog missing: %#v", patched["models"])
	}
	if models["mode"] != "merge" {
		t.Fatalf("models.mode = %#v, want merge", models["mode"])
	}
	if _, ok := models["routers"]; ok {
		t.Fatalf("legacy routers catalog was not removed: %#v", models["routers"])
	}
	providers, ok := models["providers"].(map[string]interface{})
	if !ok {
		t.Fatalf("models.providers missing or wrong type: %#v", models["providers"])
	}
	fireworks, ok := providers["fireworks"].(map[string]interface{})
	if !ok {
		t.Fatalf("fireworks custom provider missing: %#v", providers)
	}
	if fireworks["baseUrl"] != "https://api.fireworks.ai/inference/v1" ||
		fireworks["api"] != "openai-completions" ||
		fireworks["apiKey"] != "${FIREWORKS_API_KEY}" {
		t.Fatalf("fireworks provider config = %#v", fireworks)
	}
	providerModels, ok := fireworks["models"].([]interface{})
	if !ok || len(providerModels) != 1 {
		t.Fatalf("fireworks provider models = %#v", fireworks["models"])
	}
	entry, _ := providerModels[0].(map[string]interface{})
	if entry["id"] != strings.TrimPrefix(defaultFireworksModel, "fireworks/") {
		t.Fatalf("fireworks provider model id = %#v, want %s", entry["id"],
			strings.TrimPrefix(defaultFireworksModel, "fireworks/"))
	}
	agents, ok := patched["agents"].(map[string]interface{})
	if !ok {
		t.Fatalf("agents missing or wrong type: %#v", patched["agents"])
	}
	defaults, ok := agents["defaults"].(map[string]interface{})
	if !ok {
		t.Fatalf("agents.defaults missing or wrong type: %#v", agents["defaults"])
	}
	if defaults["model"] != defaultFireworksModel {
		t.Fatalf("default model not patched: %#v", defaults["model"])
	}
	agentModels, ok := defaults["models"].(map[string]interface{})
	if !ok {
		t.Fatalf("agents.defaults.models missing or wrong type: %#v", defaults["models"])
	}
	if _, ok := agentModels["fireworks/accounts/fireworks/routers/kimi-k2p5-turbo"]; ok {
		t.Fatalf("stale k2p5 alias was not removed: %#v", agentModels)
	}
	if _, ok := agentModels["fireworks/accounts/fireworks/models/kimi-k2p6"]; !ok {
		t.Fatalf("non-stale k2p6 alias was removed: %#v", agentModels)
	}
}

func TestBuildOpenClawProviderConfig_SkipsLegacyAuthProfileAndRemovesLegacyProviderCatalog(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}

	home := t.TempDir()
	configDir := filepath.Join(home, ".openclaw")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	configPath := filepath.Join(configDir, "openclaw.json")
	initialConfig := map[string]interface{}{
		"models": map[string]interface{}{
			"providers": map[string]interface{}{
				"anthropic": map[string]interface{}{
					"baseUrl": "https://api.anthropic.com",
					"models": []interface{}{
						map[string]interface{}{"id": "claude-sonnet-4-6", "maxTokens": float64(64000)},
					},
				},
			},
		},
	}
	data, _ := json.Marshal(initialConfig)
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	keys := []*types.LLMKeyConfig{{Name: "anthropic-main", Provider: "anthropic", Default: true}}
	snippet := buildOpenClawProviderConfig(keys, "anthropic-main")
	cmd := exec.Command("bash", "-c", snippet)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"ANTHROPIC_API_KEY=sk-ant-test",
		"ELASTICCLAW_GATEWAY_PASSWORD=test-gw-password",
		"OPENCLAW_DEFAULT_MODEL=anthropic/claude-sonnet-4-6",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run config snippet: %v\n%s", err, string(out))
	}

	var patched map[string]interface{}
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read patched config: %v", err)
	}
	if err := json.Unmarshal(configData, &patched); err != nil {
		t.Fatalf("parse patched config: %v", err)
	}
	if _, ok := patched["models"]; ok {
		t.Fatalf("legacy top-level models catalog was not removed: %#v", patched["models"])
	}
	gateway, ok := patched["gateway"].(map[string]interface{})
	if !ok {
		t.Fatalf("gateway missing or wrong type: %#v", patched["gateway"])
	}
	remote, ok := gateway["remote"].(map[string]interface{})
	if !ok {
		t.Fatalf("gateway.remote missing or wrong type: %#v", gateway["remote"])
	}
	if remote["password"] != "test-gw-password" {
		t.Fatalf("gateway remote password not set: %#v", remote)
	}

	// OpenClaw 2026.9.4 refuses every auth read while an Anthropic profile
	// sits in this legacy file; the key lives in its SQLite store instead.
	authPath := filepath.Join(home, ".openclaw", "agents", "main", "agent", "auth-profiles.json")
	if _, err := os.Stat(authPath); !os.IsNotExist(err) {
		t.Fatalf("legacy auth profiles file was written (stat err: %v)", err)
	}
}

// ── Shellcheck test ───────────────────────────────────────────────────────────

func TestBootstrapScript_Shellcheck(t *testing.T) {
	if _, err := exec.LookPath("shellcheck"); err != nil {
		t.Skip("shellcheck not in PATH — install it to enable this test")
	}

	cases := []struct {
		name   string
		params BootstrapParams
	}{
		{"base", baseParams()},
		{"nix_enabled", func() BootstrapParams { p := baseParams(); p.Nix = true; return p }()},
		{"docker_enabled", func() BootstrapParams { p := baseParams(); p.Docker = true; return p }()},
		{"with_github", func() BootstrapParams {
			p := baseParams()
			p.HubCfg = &types.HubConfig{
				GitHubApps: []*types.GitHubAppConfig{{AppID: 123}},
				ClawToken:  "tok",
			}
			p.GitHubRepos = []types.GitHubRepoAccess{{Repo: "org/repo", Permissions: "write"}}
			return p
		}()},
		{"oci_bridge", func() BootstrapParams {
			p := baseParams()
			p.BridgeURL = "ttl.sh/marc/claw-bridge:1w"
			return p
		}()},
		{"multi_provider_extras", func() BootstrapParams {
			p := baseParams()
			b := buildOpenClawLLMBootstrap(multiProviderKeys(), "anthropic-main", p.DefaultModel, []string{"anthropic", "openai"}, []string{"anthropic/claude-haiku-4-5", "openai/gpt-5.5"})
			p.LLMProvider = b.Provider
			p.ProviderConfig = b.ProviderConfig
			p.APIKeyAuthSync = b.APIKeyAuthSync
			p.OAuthAuthSync = b.OAuthAuthSync
			p.OnboardFlags = b.OnboardFlags
			return p
		}()},
		// The bridge runs the joined snippets with bash -c; check them as scripts too.
		{"multi_provider_snippets", BootstrapParams{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := GenerateReplicatedBootstrapScript(tc.params)
			if tc.name == "multi_provider_snippets" {
				b := buildOpenClawLLMBootstrap(multiProviderKeys(), "anthropic-main", "", []string{"anthropic", "openai"}, []string{"anthropic/claude-haiku-4-5", "openai/gpt-5.5"})
				script = "#!/bin/bash\n" + b.APIKeyAuthSync + "\n" + b.ProviderConfig + "\n"
			}
			f, err := os.CreateTemp("", "bootstrap-*.sh")
			if err != nil {
				t.Fatalf("create temp file: %v", err)
			}
			defer os.Remove(f.Name())

			if _, err := f.WriteString(script); err != nil {
				t.Fatalf("write script: %v", err)
			}
			f.Close()

			cmd := exec.Command("shellcheck", "-s", "bash",
				"-e", "SC1091", // don't check sourced files
				"-e", "SC2086", // we're ok with unquoted vars in some places
				"-e", "SC2016", // $() in single quotes is intentional (expands on remote host)
				f.Name(),
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("shellcheck failed for %s:\n%s", tc.name, string(out))
			}
		})
	}
}

// ── Stdin-pipe parse test ──────────────────────────────────────────────

// TestBootstrapScript_StdinExec executes the bootstrap script via stdin to bash with all
// network/system commands stubbed out. This is the same code path as sshRun() which uses
// sess.Stdin = strings.NewReader(script) piped to /bin/bash.
// Catches heredoc-in-stdin parse bugs that shellcheck misses (shellcheck reads from a file,
// bash -n also misses this since it doesn't actually consume heredoc bodies from stdin).
func TestBootstrapScript_StdinExec(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}

	cases := []struct {
		name   string
		params BootstrapParams
	}{
		{"base", baseParams()},
		{"with_github", func() BootstrapParams {
			p := baseParams()
			p.HubCfg = &types.HubConfig{
				GitHubApps: []*types.GitHubAppConfig{{AppID: 123}},
				ClawToken:  "tok",
			}
			p.GitHubRepos = []types.GitHubRepoAccess{{Repo: "org/repo", Permissions: "write"}}
			return p
		}()},
		{"nix_enabled", func() BootstrapParams { p := baseParams(); p.Nix = true; return p }()},
		{"docker_enabled", func() BootstrapParams { p := baseParams(); p.Docker = true; return p }()},
		// Regression: GitHub App configured but no repos — was producing empty { } group command
		{"github_app_no_repos", func() BootstrapParams {
			p := baseParams()
			p.HubCfg = &types.HubConfig{
				GitHubApps: []*types.GitHubAppConfig{{AppID: 123}},
				ClawToken:  "tok",
			}
			p.GitHubRepos = nil // no repos
			return p
		}()},
	}

	// We need to verify heredoc-in-stdin parsing works.
	// Strategy: prepend function stubs for every command and use a fake PATH
	// so the script runs to completion without actually doing anything.
	stubScript := `
set +e
# Stub everything
for cmd in curl apt-get npm sudo systemctl git gh oras python3 gpg tee chmod mv nohup; do
  eval "${cmd}() { return 0; }"
done
curl() { echo stub_curl_output; return 0; }
openclaw() {
  if [ "$1" = "--version" ]; then echo "OpenClaw 2026.7.1-2"; fi
  return 0
}
`

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := GenerateReplicatedBootstrapScript(tc.params)
			// Replace set -euo pipefail with set -uo pipefail so stubs can fail gracefully
			script = strings.Replace(script, "set -euo pipefail", "set -uo pipefail", 1)
			full := stubScript + script
			// Execute via stdin — same as sshRun()
			cmd := exec.Command("bash")
			cmd.Stdin = strings.NewReader(full)
			out, err := cmd.CombinedOutput()
			// We allow non-zero exit (stubs may fail mid-script)
			// What we're checking is no *parse* error from the heredoc-in-stdin pattern
			if err != nil && strings.Contains(string(out), "syntax error") {
				t.Errorf("bash syntax error (stdin exec) for %s:\n%s", tc.name, string(out))
			}
		})
	}
}

func TestGitHubCredentialHelper_RequiresAndVerifiesGitRegistration(t *testing.T) {
	cfg := &types.HubConfig{
		GitHubApps: []*types.GitHubAppConfig{{AppID: 123}},
		ClawToken:  "test-claw-token",
	}
	script := buildGitHubCredentialHelper(cfg, "https://hub.example.com", "claw-123", nil)

	assertContains(t, script, "set -euo pipefail", "strict shell mode")
	assertContains(t, script, `if [ -z "${HOME:-}" ]; then`, "HOME fallback")
	assertContains(t, script, "cannot configure git credential helper", "HOME validation error")
	assertContains(t, script, "Configuring GitHub credential helper for user=$(whoami) home=$HOME", "user and HOME log")
	assertContains(t, script, "sudo apt-get install -y git", "mandatory git install")
	assertContains(t, script, "git config --global credential.helper /usr/local/bin/elasticclaw-git-credentials", "git helper registration")
	assertContains(t, script, "git config --global credential.useHttpPath true", "git credential cache key must include repo path")
	assertContains(t, script, "git config --global --get-all credential.helper | grep -Fx /usr/local/bin/elasticclaw-git-credentials >/dev/null", "git helper verification")
	assertContains(t, script, "git config --show-origin --global --get-all credential.helper", "git helper origin log")
	assertContains(t, script, "url.https://github.com/.insteadOf", "force HTTPS for github.com remotes")
	assertContains(t, script, "git@github.com:", "rewrite SSH scp-style remotes")
	assertContains(t, script, "ssh://git@github.com/", "rewrite SSH URL remotes")
	assertContains(t, script, "did not return a GitHub token after retries", "token mint smoke")
	assertContains(t, script, "rewrote origin to HTTPS", "post-clone SSH remote rewrite")
	assertNotContains(t, script, "sudo apt-get install -y git 2>/dev/null || true", "git install must not be silently optional")
	assertNotContains(t, script, githubCredentialHelperSkipPrefix, "configured helper must not be a skip marker")

	gitConfigIdx := strings.Index(script, "git config --global credential.helper /usr/local/bin/elasticclaw-git-credentials")
	ghInstallIdx := strings.Index(script, "Installing gh CLI")
	if gitConfigIdx == -1 || ghInstallIdx == -1 {
		t.Fatalf("expected git config and gh install markers in helper script")
	}
	if gitConfigIdx > ghInstallIdx {
		t.Fatalf("mandatory git credential helper registration must happen before optional gh install")
	}
}

func TestShouldInstallGitHubCredentialHelper(t *testing.T) {
	t.Parallel()
	if shouldInstallGitHubCredentialHelper(&types.HubConfig{}, "") {
		t.Fatal("empty config should not install helper")
	}
	if !shouldInstallGitHubCredentialHelper(&types.HubConfig{
		GitHubApps: []*types.GitHubAppConfig{{AppID: 1}},
	}, "") {
		t.Fatal("hub GitHub apps should install helper")
	}
	// Unknown workspace name with no apps on disk (repos alone also cannot mint).
	if shouldInstallGitHubCredentialHelper(&types.HubConfig{}, "nonexistent-workspace-xyz") {
		t.Fatal("missing workspace apps should not install helper")
	}
}

func TestBuildGitHubCredentialHelperBuildsWhenClawTokenPresent(t *testing.T) {
	// Install script is produced whenever the caller decides to install;
	// hub-level GitHubApps are not required to *build* the script (workspace
	// apps are enough for shouldInstall). Missing claw token still skips.
	cfg := &types.HubConfig{ClawToken: "test-claw-token"}
	script := buildGitHubCredentialHelper(cfg, "https://hub.example.com", "claw-123", []types.GitHubRepoAccess{{Repo: "o/r"}})
	if strings.HasPrefix(script, githubCredentialHelperSkipPrefix) {
		t.Fatalf("expected install script when claw token present, got skip:\n%s", script)
	}
	assertContains(t, script, "/usr/local/bin/elasticclaw-git-credentials", "helper binary path")
	assertContains(t, script, "https://hub.example.com/api/github/token/claw-123", "token URL")

	skip := buildGitHubCredentialHelper(&types.HubConfig{}, "https://hub.example.com", "claw-123", nil)
	if !strings.HasPrefix(skip, githubCredentialHelperSkipPrefix) {
		t.Fatalf("expected skip without claw token, got:\n%s", skip)
	}
}

func TestClawWorkspaceNamePrefersTemplateThenWorkflowTag(t *testing.T) {
	t.Parallel()
	if got := clawWorkspaceName("adversaries", `[]`); got != "adversaries" {
		t.Fatalf("template preferred: got %q", got)
	}
	if got := clawWorkspaceName("", `["workspace:eng","workflow:issue"]`); got != "eng" {
		t.Fatalf("workflow tag fallback: got %q", got)
	}
	if got := clawWorkspaceName("", `["factory:foo"]`); got != "" {
		t.Fatalf("no workspace tag: got %q", got)
	}
}

// ── Container integration test ────────────────────────────────────────────────

func TestBootstrapScript_ContainerRun(t *testing.T) {
	if os.Getenv("ELASTICCLAW_CONTAINER_TESTS") == "" {
		t.Skip("set ELASTICCLAW_CONTAINER_TESTS=1 to run container integration tests")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not in PATH")
	}

	// Start a mock hub that the container bootstrap will connect to
	mockHub := newMockHub(t)
	defer mockHub.Close()

	p := baseParams()
	p.HubURL = mockHub.URL()
	p.BridgeURL = os.Getenv("ELASTICCLAW_TEST_BRIDGE_URL")
	if p.BridgeURL == "" {
		t.Skip("set ELASTICCLAW_TEST_BRIDGE_URL to a real claw-bridge binary URL")
	}

	script := GenerateReplicatedBootstrapScript(p)

	// Write script to a temp file to mount into container
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "bootstrap.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	// Run in Ubuntu 24.04 container — same base as Replicated VMs
	cmd := exec.Command("docker", "run", "--rm",
		"--network=host", // so container can reach mock hub on localhost
		"-v", scriptPath+":/bootstrap.sh:ro",
		"-e", "HOME=/root",
		"ubuntu:24.04",
		"bash", "-c",
		// Stub out slow/network steps for container test
		`
apt-get() { echo "STUB apt-get $*"; }; export -f apt-get
# Run bootstrap but intercept the long-running parts
bash /bootstrap.sh 2>&1
`,
	)

	out, err := cmd.CombinedOutput()
	t.Logf("Container output:\n%s", string(out))

	if err != nil {
		t.Errorf("container bootstrap failed: %v", err)
	}
}

// ── Single-provider golden files ─────────────────────────────────────────────

// bootstrapGoldenFixture is a single-provider claw whose OpenClaw bootstrap
// output was captured in testdata/bootstrap_golden.json at the anchor sha, before
// multi-provider support existed. providers lists the stored provider sets
// that must keep producing exactly that output.
type bootstrapGoldenFixture struct {
	name         string
	keys         types.LLMKeysList
	keyName      string
	defaultModel string
	providers    [][]string
}

func bootstrapGoldenFixtures() []bootstrapGoldenFixture {
	return []bootstrapGoldenFixture{
		{
			name:         "anthropic",
			keys:         types.LLMKeysList{{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true}},
			keyName:      "anthropic-main",
			defaultModel: "anthropic/claude-sonnet-4-6",
			providers:    [][]string{nil, {"anthropic"}, {"anthropic", "anthropic"}},
		},
		{
			name: "anthropic_with_openai_key",
			keys: types.LLMKeysList{
				{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
				{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai", Default: true},
			},
			keyName:      "",
			defaultModel: "anthropic/claude-sonnet-4-6",
			providers:    [][]string{nil, {"anthropic"}, {"anthropic", "anthropic"}},
		},
		{
			name:         "openai",
			keys:         types.LLMKeysList{{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai", Default: true}},
			keyName:      "openai-main",
			defaultModel: "openai/gpt-5.5",
			providers:    [][]string{nil, {"openai"}, {"openai", "openai"}},
		},
		{
			name: "codex_oauth",
			keys: types.LLMKeysList{
				{Name: "codex-main", Provider: "codex", AuthProfile: "codex-oauth", Default: true},
				{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai"},
			},
			keyName:      "codex-main",
			defaultModel: defaultCodexModel,
			providers:    [][]string{nil, {"codex"}, {"codex", "codex"}, {"codex", "openai"}},
		},
		{
			name:         "grok",
			keys:         types.LLMKeysList{{Name: "grok-main", Provider: "grok", APIKey: "sk-test-grok", Default: true}},
			keyName:      "grok-main",
			defaultModel: "grok/grok-4",
			providers:    [][]string{nil, {"grok"}, {"grok", "grok"}},
		},
		{
			name:         "grok_oauth",
			keys:         types.LLMKeysList{{Name: "grok-oauth", Provider: "grok", AuthProfile: "grok-oauth", Default: true}},
			keyName:      "grok-oauth",
			defaultModel: "grok/grok-4",
			providers:    [][]string{nil, {"grok"}, {"grok", "grok"}},
		},
		{
			name:         "fireworks",
			keys:         types.LLMKeysList{{Name: "fireworks-main", Provider: "fireworks", APIKey: "sk-test-fireworks", Default: true}},
			keyName:      "fireworks-main",
			defaultModel: "fireworks/accounts/fireworks/models/kimi-k2p7-code",
			providers:    [][]string{nil, {"fireworks"}, {"fireworks", "fireworks"}},
		},
		{
			name:         "ollama",
			keys:         types.LLMKeysList{{Name: "ollama-local", Provider: "ollama", Default: true, DefaultModel: "ollama/qwen2.5-coder:1.5b"}},
			keyName:      "ollama-local",
			defaultModel: "ollama/qwen2.5-coder:1.5b",
			providers:    [][]string{nil, {"ollama"}, {"ollama", "ollama"}},
		},
		{
			// A template openai/... model on an Anthropic default key stores
			// ["openai"]; a one-element set never changes bootstrap.
			name: "mismatch_openai_model_on_anthropic_key",
			keys: types.LLMKeysList{
				{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
				{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai", Default: true},
			},
			keyName:      "anthropic-main",
			defaultModel: "openai/gpt-5.5",
			providers:    [][]string{{"openai"}},
		},
	}
}

// bootstrapGoldenScript renders the replicated bootstrap script for the
// golden files from baseParams and the OpenClaw LLM fields.
func bootstrapGoldenScript(defaultModel, provider, providerConfig, apiKeyAuthSync, oauthAuthSync, onboardFlags string) string {
	p := baseParams()
	p.DefaultModel = defaultModel
	p.LLMProvider = provider
	p.ProviderConfig = providerConfig
	p.APIKeyAuthSync = apiKeyAuthSync
	p.OAuthAuthSync = oauthAuthSync
	p.OnboardFlags = onboardFlags
	return GenerateReplicatedBootstrapScript(p)
}

var (
	bootstrapGoldenMu   sync.Mutex
	bootstrapGoldenData = map[string]map[string]map[string]string{}
)

// readBootstrapGolden returns one captured field of one fixture from
// testdata/bootstrap_golden.json ({fixture: {field: output}}).
func readBootstrapGolden(t *testing.T, fixture, field string) string {
	t.Helper()
	return readBootstrapGoldenFile(t, "bootstrap_golden.json", fixture, field)
}

// readBootstrapGoldenFile returns one captured field of one fixture from
// testdata/<file> ({fixture: {field: output}}), loading each file once.
func readBootstrapGoldenFile(t *testing.T, file, fixture, field string) string {
	t.Helper()
	bootstrapGoldenMu.Lock()
	defer bootstrapGoldenMu.Unlock()
	golden, ok := bootstrapGoldenData[file]
	if !ok {
		data, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatalf("load bootstrap golden: %v", err)
		}
		if err := json.Unmarshal(data, &golden); err != nil {
			t.Fatalf("load bootstrap golden: %v", err)
		}
		bootstrapGoldenData[file] = golden
	}
	value, ok := golden[fixture][field]
	if !ok {
		t.Fatalf("golden %s.%s missing from testdata/%s", fixture, field, file)
	}
	return value
}

// bootstrapGoldenFields maps the golden file field names to the bundle fields
// and the replicated bootstrap script rendered from them.
func bootstrapGoldenFields(defaultModel string, b openClawLLMBootstrap) map[string]string {
	return map[string]string{
		"provider":          b.Provider,
		"provider_config":   b.ProviderConfig,
		"api_key_auth_sync": b.APIKeyAuthSync,
		"oauth_auth_sync":   b.OAuthAuthSync,
		"onboard_flags":     b.OnboardFlags,
		"script":            bootstrapGoldenScript(defaultModel, b.Provider, b.ProviderConfig, b.APIKeyAuthSync, b.OAuthAuthSync, b.OnboardFlags),
	}
}

// todayOpenClawLLMBootstrap is what the provisioning paths built before the
// bundle existed: the four unchanged builders, called directly.
func todayOpenClawLLMBootstrap(keys []*types.LLMKeyConfig, keyName, defaultModel string) openClawLLMBootstrap {
	return openClawLLMBootstrap{
		Provider:       resolveActiveProvider(keys, keyName),
		ProviderConfig: buildOpenClawProviderConfig(keys, keyName),
		APIKeyAuthSync: buildOpenClawAPIKeyAuthSyncShell(keys, keyName),
		OAuthAuthSync:  buildOpenClawOAuthAuthSyncShell(keys, keyName),
		OnboardFlags:   buildOnboardFlags(keys, keyName, defaultModel),
	}
}

// TestBootstrapScriptGoldenSingleProvider pins today's OpenClaw LLM builders,
// the bundle for every single-provider stored set, and the replicated
// bootstrap script to the output captured at the anchor sha, so an accidental
// edit of an existing builder is caught too (FR5, AC3).
func TestBootstrapScriptGoldenSingleProvider(t *testing.T) {
	for _, fx := range bootstrapGoldenFixtures() {
		t.Run(fx.name, func(t *testing.T) {
			want := map[string]string{}
			for field := range bootstrapGoldenFields("", openClawLLMBootstrap{}) {
				want[field] = readBootstrapGolden(t, fx.name, field)
			}
			for field, value := range bootstrapGoldenFields(fx.defaultModel, todayOpenClawLLMBootstrap(fx.keys, fx.keyName, fx.defaultModel)) {
				if value != want[field] {
					t.Errorf("builders: %s differs from golden file %s.%s.golden", field, fx.name, field)
				}
			}
			for _, providers := range fx.providers {
				b := buildOpenClawLLMBootstrap(fx.keys, fx.keyName, fx.defaultModel, providers, nil)
				for field, value := range bootstrapGoldenFields(fx.defaultModel, b) {
					if value != want[field] {
						t.Errorf("bundle with providers %q: %s differs from golden file %s.%s.golden", providers, field, fx.name, field)
					}
				}
			}
		})
	}
}

// stageModelsGoldenFixture is a claw with stored OpenAI stage ids, the only
// case whose bootstrap Stage B changes (exact-id seeding, B-D6). Its output
// is captured in testdata/bootstrap_golden_stage_models.json.
type stageModelsGoldenFixture struct {
	bootstrapGoldenFixture
	stageModels []string
	// seeded is the exact id list the seed snippet must carry.
	seeded []string
}

func stageModelsGoldenFixtures() []stageModelsGoldenFixture {
	return []stageModelsGoldenFixture{
		{
			bootstrapGoldenFixture: bootstrapGoldenFixture{
				name:         "openai_stage_models",
				keys:         types.LLMKeysList{{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai", Default: true}},
				keyName:      "openai-main",
				defaultModel: "openai/gpt-5.5",
				providers:    [][]string{{"openai"}},
			},
			stageModels: []string{"openai/gpt-5.4-mini", "openai/gpt-5.5"},
			seeded:      []string{"openai/gpt-5.4-mini"},
		},
		{
			bootstrapGoldenFixture: bootstrapGoldenFixture{
				name:         "anthropic_openai_extra_stage_models",
				keys:         multiProviderKeys(),
				keyName:      "anthropic-main",
				defaultModel: "anthropic/claude-sonnet-4-6",
				providers:    [][]string{{"anthropic", "openai"}},
			},
			stageModels: []string{"anthropic/claude-haiku-4-5", "openai/gpt-5.5"},
			seeded:      []string{"openai/gpt-5.5"},
		},
	}
}

// TestBootstrapScriptGoldenOpenAIStageModels pins the bootstrap of claws with
// OpenAI stage ids: the bundle and the replicated script match the golden
// file, ProviderConfig is the seed snippet in front of the bundle without
// stage ids, and the snippet's payload decodes to exactly the expected ids.
func TestBootstrapScriptGoldenOpenAIStageModels(t *testing.T) {
	const file = "bootstrap_golden_stage_models.json"
	for _, fx := range stageModelsGoldenFixtures() {
		t.Run(fx.name, func(t *testing.T) {
			b := buildOpenClawLLMBootstrap(fx.keys, fx.keyName, fx.defaultModel, fx.providers[0], fx.stageModels)
			for field, value := range bootstrapGoldenFields(fx.defaultModel, b) {
				if value != readBootstrapGoldenFile(t, file, fx.name, field) {
					t.Errorf("%s differs from golden %s.%s", field, fx.name, field)
				}
			}
			without := buildOpenClawLLMBootstrap(fx.keys, fx.keyName, fx.defaultModel, fx.providers[0], nil)
			seed := buildOpenClawExtraProviderConfig(fx.seeded)
			if b.ProviderConfig != seed+"\n"+without.ProviderConfig {
				t.Fatalf("ProviderConfig is not the seed snippet + the bundle without stage ids:\n%s", b.ProviderConfig)
			}
			encoded, _, ok := strings.Cut(strings.TrimPrefix(seed, "ELASTICCLAW_SEED_MODELS_B64='"), "'")
			if !ok {
				t.Fatalf("seed snippet does not start with the payload assignment:\n%s", seed)
			}
			raw, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				t.Fatalf("decode payload: %v", err)
			}
			var ids []string
			if err := json.Unmarshal(raw, &ids); err != nil || !slices.Equal(ids, fx.seeded) {
				t.Fatalf("payload = %s (%v), want %q", raw, err, fx.seeded)
			}
			assertNotContains(t, b.ProviderConfig, "'openai/*'] =", "a Stage A wildcard write")
		})
	}
}

// ── Multi-provider bootstrap ─────────────────────────────────────────────────

func multiProviderKeys() types.LLMKeysList {
	return types.LLMKeysList{
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
		{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai", Default: true},
	}
}

func TestExtraLLMProviders(t *testing.T) {
	keys := multiProviderKeys()
	codexKeys := types.LLMKeysList{
		{Name: "codex-main", Provider: "codex", AuthProfile: "codex-oauth", Default: true},
		{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai", Default: true},
	}
	allKeys := append(multiProviderKeys(),
		&types.LLMKeyConfig{Name: "fireworks-main", Provider: "fireworks", APIKey: "sk-test-fireworks"},
		&types.LLMKeyConfig{Name: "ollama-local", Provider: "ollama"},
		&types.LLMKeyConfig{Name: "grok-main", Provider: "grok", APIKey: "sk-test-grok"},
	)
	ambiguousOpenAI := types.LLMKeysList{
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
		{Name: "openai-a", Provider: "openai", APIKey: "sk-test-a"},
		{Name: "openai-b", Provider: "openai", APIKey: "sk-test-b"},
	}
	noAPIKeyOpenAI := types.LLMKeysList{
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
		{Name: "openai-profile", Provider: "openai", AuthProfile: "openai-oauth"},
	}
	anthropicOnly := types.LLMKeysList{
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
	}

	// Stage ids of the claw; the default model is not one of them.
	stageModels := []string{"anthropic/claude-haiku-4-5", "openai/gpt-5.4-mini"}
	seeded := []string{"openai/gpt-5.4-mini"}
	cases := []struct {
		name       string
		keys       types.LLMKeysList
		providers  []string
		active     string
		wantExtras []string
		wantSeed   []string
	}{
		{name: "nil set", keys: keys, active: "anthropic"},
		{name: "single provider", keys: keys, providers: []string{"anthropic"}, active: "anthropic"},
		{name: "repeated single provider", keys: keys, providers: []string{"anthropic", "anthropic"}, active: "anthropic"},
		{name: "single openai set on anthropic key", keys: keys, providers: []string{"openai"}, active: "anthropic"},
		{name: "single openai set on openai key", keys: keys, providers: []string{"openai"}, active: "openai", wantSeed: seeded},
		{name: "anthropic active with openai", keys: keys, providers: []string{"anthropic", "openai"}, active: "anthropic", wantExtras: []string{"openai"}, wantSeed: seeded},
		{name: "openai active with anthropic", keys: keys, providers: []string{"openai", "anthropic"}, active: "openai", wantExtras: []string{"anthropic"}, wantSeed: seeded},
		{name: "codex active with openai shares the runtime", keys: codexKeys, providers: []string{"codex", "openai"}, active: "codex"},
		{name: "unsupported providers dropped", keys: allKeys, providers: []string{"anthropic", "fireworks", "ollama", "grok"}, active: "anthropic", wantExtras: nil},
		{name: "order stable and deduplicated", keys: allKeys, providers: []string{"fireworks", "openai", "anthropic", "openai", "anthropic"}, active: "fireworks", wantExtras: []string{"openai", "anthropic"}, wantSeed: seeded},
		{name: "openai without key", keys: anthropicOnly, providers: []string{"anthropic", "openai"}, active: "anthropic"},
		{name: "several openai entries use the exported first", keys: ambiguousOpenAI, providers: []string{"anthropic", "openai"}, active: "anthropic", wantExtras: []string{"openai"}, wantSeed: seeded},
		{name: "openai without api key", keys: noAPIKeyOpenAI, providers: []string{"anthropic", "openai"}, active: "anthropic"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extras := extraLLMProviders(tc.keys, "", tc.providers, tc.active)
			if !slices.Equal(extras, tc.wantExtras) {
				t.Fatalf("extraLLMProviders = %q, want %q", extras, tc.wantExtras)
			}
			if distinctProviderCount(tc.providers) <= 1 && extras != nil {
				t.Fatalf("extraLLMProviders = %#v, want nil for a single-provider set", extras)
			}
			if seed := openAIStageModelsToSeed(tc.providers, tc.active, extras, stageModels, "openai/gpt-5.5"); !slices.Equal(seed, tc.wantSeed) {
				t.Fatalf("openAIStageModelsToSeed = %q, want %q", seed, tc.wantSeed)
			}
		})
	}
}

func TestBuildOpenClawExtraProviderConfigSeedsExactIDs(t *testing.T) {
	if got := buildOpenClawExtraProviderConfig(nil); got != "" {
		t.Fatalf("expected no snippet without ids, got %q", got)
	}
	// Forged ids reach the snippet as data only and are skipped by Python;
	// Anthropic ids need no entry.
	snippet := buildOpenClawExtraProviderConfig([]string{
		"openai/gpt-5.4-mini", "anthropic/claude-haiku-4-5", "openai/x';touch pwned;'", "openai/y\n", `openai/$(touch pwned)`,
	})
	for _, secret := range []string{"sk-test", "anthropic-main", "openai-main", "gpt-", "claude-", "pwned", "$("} {
		assertNotContains(t, snippet, secret, "no model id, key name or key value")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}

	seededEntry := map[string]any{"agentRuntime": map[string]any{"id": "openclaw"}}
	run := func(t *testing.T, home string) []byte {
		t.Helper()
		cmd := exec.Command("bash", "-c", snippet)
		cmd.Env = append(os.Environ(), "HOME="+home)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("run extra provider config: %v\n%s", err, out)
		}
		data, err := os.ReadFile(filepath.Join(home, ".openclaw", "openclaw.json"))
		if err != nil {
			t.Fatalf("read openclaw.json: %v", err)
		}
		return data
	}
	runWith := func(t *testing.T, initial map[string]any) map[string]any {
		t.Helper()
		home := t.TempDir()
		if initial != nil {
			if err := os.MkdirAll(filepath.Join(home, ".openclaw"), 0o700); err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(initial)
			if err := os.WriteFile(filepath.Join(home, ".openclaw", "openclaw.json"), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var got map[string]any
		if err := json.Unmarshal(run(t, home), &got); err != nil {
			t.Fatalf("parse openclaw.json: %v", err)
		}
		return got
	}
	defaultsOf := func(config map[string]any) map[string]any {
		return config["agents"].(map[string]any)["defaults"].(map[string]any)
	}

	t.Run("anthropic initial keeps other entries", func(t *testing.T) {
		got := runWith(t, map[string]any{"agents": map[string]any{"defaults": map[string]any{
			"model":  "anthropic/claude-sonnet-4-6",
			"models": map[string]any{"anthropic/claude-opus-5": map[string]any{}},
		}}})
		defaults := defaultsOf(got)
		want := map[string]any{"anthropic/claude-opus-5": map[string]any{}, "openai/gpt-5.4-mini": seededEntry}
		if !reflect.DeepEqual(defaults["models"], want) {
			t.Fatalf("models = %#v, want %#v", defaults["models"], want)
		}
		if defaults["model"] != "anthropic/claude-sonnet-4-6" {
			t.Fatalf("default model changed: %v", defaults["model"])
		}
	})
	t.Run("openai initial keeps its default entry", func(t *testing.T) {
		own := map[string]any{"agentRuntime": map[string]any{"id": "openclaw"}}
		got := runWith(t, map[string]any{"agents": map[string]any{"defaults": map[string]any{
			"model":  "openai/gpt-5.5",
			"models": map[string]any{"openai/gpt-5.5": own},
		}}})
		want := map[string]any{"openai/gpt-5.5": own, "openai/gpt-5.4-mini": seededEntry}
		if models := defaultsOf(got)["models"]; !reflect.DeepEqual(models, want) {
			t.Fatalf("models = %#v, want %#v", models, want)
		}
	})
	t.Run("no file creates only the seeded ids", func(t *testing.T) {
		got := runWith(t, nil)
		want := map[string]any{"agents": map[string]any{"defaults": map[string]any{"models": map[string]any{"openai/gpt-5.4-mini": seededEntry}}}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("config = %#v, want %#v", got, want)
		}
	})
	t.Run("models not a dict is replaced", func(t *testing.T) {
		got := runWith(t, map[string]any{"agents": map[string]any{"defaults": map[string]any{"models": []any{"x"}}}})
		want := map[string]any{"openai/gpt-5.4-mini": seededEntry}
		if models := defaultsOf(got)["models"]; !reflect.DeepEqual(models, want) {
			t.Fatalf("models = %#v, want %#v", models, want)
		}
	})
	t.Run("rerun is idempotent", func(t *testing.T) {
		home := t.TempDir()
		first := run(t, home)
		if second := run(t, home); string(second) != string(first) {
			t.Fatalf("second run changed openclaw.json:\n%s\n---\n%s", first, second)
		}
	})
}

func TestBuildOpenClawExtraAPIKeyAuthSyncShell(t *testing.T) {
	keys := multiProviderKeys()
	for _, tc := range []struct{ provider, profile, envVar, keyName, keyValue string }{
		{"openai", "openai:default", "OPENAI_API_KEY", "openai-main", "sk-test-openai"},
		{"anthropic", "anthropic:default", "ANTHROPIC_API_KEY", "anthropic-main", "sk-test-anthropic"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			shell := buildOpenClawExtraAPIKeyAuthSyncShell(keys, "", []string{tc.provider})
			assertContains(t, shell, "openclaw models auth paste-api-key", "uses OpenClaw to persist the auth store")
			assertContains(t, shell, "--provider "+tc.provider, "writes the provider's auth")
			assertContains(t, shell, "--profile-id "+tc.profile, "uses the provider's default profile id")
			assertContains(t, shell, tc.envVar, "reads the provider's env var")
			assertContains(t, shell, "[auth-sync] "+tc.provider+": paste failed", "logs a greppable failure marker")
			assertNotContains(t, shell, tc.keyValue, "the key value")
			assertNotContains(t, shell, tc.keyName, "the key name")
		})
	}
	t.Run("both extras in order", func(t *testing.T) {
		shell := buildOpenClawExtraAPIKeyAuthSyncShell(keys, "", []string{"openai", "anthropic"})
		if i, j := strings.Index(shell, "--provider openai"), strings.Index(shell, "--provider anthropic"); i < 0 || j < 0 || i > j {
			t.Fatalf("expected openai block before anthropic block:\n%s", shell)
		}
	})
	t.Run("provider without P2 key gets no block", func(t *testing.T) {
		anthropicOnly := types.LLMKeysList{{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true}}
		if shell := buildOpenClawExtraAPIKeyAuthSyncShell(anthropicOnly, "", []string{"openai"}); shell != "" {
			t.Fatalf("expected no block, got %q", shell)
		}
	})
	t.Run("provider outside the closed table gets no block", func(t *testing.T) {
		grok := types.LLMKeysList{{Name: "grok-main", Provider: "grok", APIKey: "sk-test-grok"}}
		if shell := buildOpenClawExtraAPIKeyAuthSyncShell(grok, "", []string{"grok"}); shell != "" {
			t.Fatalf("expected no block, got %q", shell)
		}
	})
}

// fakeOpenClawHome returns a temp HOME whose bin/openclaw is the given shell
// script, plus the PATH that puts it first.
func fakeOpenClawHome(t *testing.T, fake string) (home, path string) {
	t.Helper()
	home = t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bin, "openclaw"), []byte(fake), 0o755); err != nil {
		t.Fatalf("write fake openclaw: %v", err)
	}
	return home, bin + ":" + os.Getenv("PATH")
}

func requireBashAndPython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}
}

func TestExtraAPIKeyAuthSyncPassesKeyOnStdinOnly(t *testing.T) {
	requireBashAndPython(t)
	const sentinel = "sk-test-SENTINEL-1234"
	keys := types.LLMKeysList{
		{Name: "anthropic-main", Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
		{Name: "openai-main", Provider: "openai", APIKey: sentinel, Default: true},
	}
	shell := buildOpenClawExtraAPIKeyAuthSyncShell(keys, "", []string{"openai"})
	assertNotContains(t, shell, sentinel, "the key value")

	home, path := fakeOpenClawHome(t, "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$HOME/argv\"\ncat > \"$HOME/stdin\"\n")
	cmd := exec.Command("bash", "-c", shell)
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+path, "OPENAI_API_KEY="+sentinel)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run extra auth sync: %v\n%s", err, out)
	}
	if strings.Contains(string(out), sentinel) {
		t.Fatalf("key leaked to stdout/stderr: %s", out)
	}
	argv, err := os.ReadFile(filepath.Join(home, "argv"))
	if err != nil {
		t.Fatalf("openclaw was not called: %v", err)
	}
	if strings.Contains(string(argv), sentinel) {
		t.Fatalf("key leaked into argv: %s", argv)
	}
	assertContains(t, string(argv), "--provider openai --profile-id openai:default", "pastes the openai profile")
	stdinPath := filepath.Join(home, "stdin")
	if stdin, _ := os.ReadFile(stdinPath); strings.TrimSpace(string(stdin)) != sentinel {
		t.Fatalf("key not passed on stdin: %q", stdin)
	}
	err = filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == stdinPath {
			return err
		}
		if data, _ := os.ReadFile(p); strings.Contains(string(data), sentinel) {
			t.Errorf("key written to %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk home: %v", err)
	}
}

// failingPasteOpenClaw fails the paste for $FAIL_PROVIDER and records the
// other pastes as $HOME/pasted-<provider>.
const failingPasteOpenClaw = `#!/bin/sh
provider=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "--provider" ]; then provider="$arg"; fi
  prev="$arg"
done
if [ "$provider" = "${FAIL_PROVIDER:-}" ]; then
  cat >/dev/null
  exit 1
fi
cat > "$HOME/pasted-$provider"
`

func TestExtraAPIKeyAuthSyncFailureIsNonFatal(t *testing.T) {
	requireBashAndPython(t)
	keys := multiProviderKeys()
	run := func(t *testing.T, keyName string, providers []string, failProvider string) (home string, stderr string, err error) {
		t.Helper()
		shell := buildOpenClawLLMBootstrap(keys, keyName, "", providers, nil).APIKeyAuthSync
		home, path := fakeOpenClawHome(t, failingPasteOpenClaw)
		cmd := exec.Command("bash", "-c", shell)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+path, "FAIL_PROVIDER="+failProvider,
			"ANTHROPIC_API_KEY=sk-test-anthropic", "OPENAI_API_KEY=sk-test-openai")
		var errBuf strings.Builder
		cmd.Stderr = &errBuf
		err = cmd.Run()
		return home, errBuf.String(), err
	}

	t.Run("failing extra paste is non-fatal", func(t *testing.T) {
		home, stderr, err := run(t, "anthropic-main", []string{"anthropic", "openai"}, "openai")
		if err != nil {
			t.Fatalf("joined auth sync failed: %v\n%s", err, stderr)
		}
		if pasted, _ := os.ReadFile(filepath.Join(home, "pasted-anthropic")); strings.TrimSpace(string(pasted)) != "sk-test-anthropic" {
			t.Fatalf("initial anthropic key not pasted: %q", pasted)
		}
		assertContains(t, stderr, "[auth-sync] openai: paste failed", "logs the extra failure")
	})
	t.Run("failing extra paste alone is non-fatal", func(t *testing.T) {
		_, stderr, err := run(t, "openai-main", []string{"openai", "anthropic"}, "anthropic")
		if err != nil {
			t.Fatalf("extras-only auth sync failed: %v\n%s", err, stderr)
		}
		assertContains(t, stderr, "[auth-sync] anthropic: paste failed", "logs the extra failure")
	})
	t.Run("failing initial paste is still fatal", func(t *testing.T) {
		home, stderr, err := run(t, "anthropic-main", []string{"anthropic", "openai"}, "anthropic")
		if err == nil {
			t.Fatalf("expected the initial paste failure to fail the joined script\n%s", stderr)
		}
		if pasted, _ := os.ReadFile(filepath.Join(home, "pasted-openai")); strings.TrimSpace(string(pasted)) != "sk-test-openai" {
			t.Fatalf("extra openai key not pasted first: %q", pasted)
		}
	})
}

func TestBuildOpenClawLLMBootstrapOrder(t *testing.T) {
	keys := multiProviderKeys()

	t.Run("anthropic initial with openai extra", func(t *testing.T) {
		today := todayOpenClawLLMBootstrap(keys, "anthropic-main", "anthropic/claude-sonnet-4-6")
		b := buildOpenClawLLMBootstrap(keys, "anthropic-main", "anthropic/claude-sonnet-4-6", []string{"anthropic", "openai"}, []string{"anthropic/claude-haiku-4-5", "openai/gpt-5.5"})
		extraConfig := buildOpenClawExtraProviderConfig([]string{"openai/gpt-5.5"})
		if b.ProviderConfig != extraConfig+"\n"+today.ProviderConfig {
			t.Fatalf("ProviderConfig is not extra snippet + today's snippet:\n%s", b.ProviderConfig)
		}
		extraAuth := buildOpenClawExtraAPIKeyAuthSyncShell(keys, "", []string{"openai"})
		if extraAuth == "" || b.APIKeyAuthSync != extraAuth+"\n"+today.APIKeyAuthSync {
			t.Fatalf("APIKeyAuthSync is not extra block + today's block:\n%s", b.APIKeyAuthSync)
		}
		if b.OAuthAuthSync != today.OAuthAuthSync || b.OnboardFlags != today.OnboardFlags || b.Provider != today.Provider {
			t.Fatalf("OAuthAuthSync, OnboardFlags or Provider changed: %+v", b)
		}
	})
	t.Run("openai initial with anthropic extra", func(t *testing.T) {
		today := todayOpenClawLLMBootstrap(keys, "openai-main", "openai/gpt-5.5")
		b := buildOpenClawLLMBootstrap(keys, "openai-main", "openai/gpt-5.5", []string{"openai", "anthropic"}, []string{"openai/gpt-5.4-mini", "openai/gpt-5.5"})
		extraConfig := buildOpenClawExtraProviderConfig([]string{"openai/gpt-5.4-mini"})
		if b.ProviderConfig != extraConfig+"\n"+today.ProviderConfig {
			t.Fatalf("ProviderConfig is not extra snippet + today's snippet:\n%s", b.ProviderConfig)
		}
		if today.APIKeyAuthSync != "" {
			t.Fatalf("today's openai auth sync is expected to be empty, got %q", today.APIKeyAuthSync)
		}
		if want := buildOpenClawExtraAPIKeyAuthSyncShell(keys, "", []string{"anthropic"}); b.APIKeyAuthSync != want {
			t.Fatalf("APIKeyAuthSync = %q, want the anthropic extra block only", b.APIKeyAuthSync)
		}
		if b.OAuthAuthSync != today.OAuthAuthSync || b.OnboardFlags != today.OnboardFlags || b.Provider != "openai" {
			t.Fatalf("OAuthAuthSync, OnboardFlags or Provider changed: %+v", b)
		}
	})
}

func TestOpenClawLLMBootstrapSingleProviderIdentical(t *testing.T) {
	for _, fx := range bootstrapGoldenFixtures() {
		today := todayOpenClawLLMBootstrap(fx.keys, fx.keyName, fx.defaultModel)
		for _, providers := range fx.providers {
			if got := buildOpenClawLLMBootstrap(fx.keys, fx.keyName, fx.defaultModel, providers, nil); got != today {
				t.Errorf("%s with providers %q: bundle differs from today's builders", fx.name, providers)
			}
		}
	}
}

func TestOpenClawProviderConfigExtraFailureIsNonFatal(t *testing.T) {
	requireBashAndPython(t)
	realPython, _ := exec.LookPath("python3")
	snippet := buildOpenClawLLMBootstrap(multiProviderKeys(), "anthropic-main", "anthropic/claude-sonnet-4-6", []string{"anthropic", "openai"}, []string{"openai/gpt-5.5"}).ProviderConfig
	// python3 shim that fails for the snippet containing $FAIL_MARKER and runs
	// the real interpreter otherwise.
	shim := "#!/bin/bash\nscript=$(cat)\ncase \"$script\" in *\"$FAIL_MARKER\"*) exit 1 ;; esac\nprintf '%s\\n' \"$script\" | " + shellQuote(realPython) + " \"$@\"\n"
	run := func(t *testing.T, failMarker string) error {
		t.Helper()
		home := t.TempDir()
		bin := filepath.Join(home, "bin")
		if err := os.MkdirAll(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "python3"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", snippet)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"), "FAIL_MARKER="+failMarker)
		out, err := cmd.CombinedOutput()
		if err == nil && !strings.Contains(string(out), "OpenClaw config patched") {
			t.Fatalf("base snippet did not run:\n%s", out)
		}
		return err
	}
	if err := run(t, "OpenClaw extra providers registered"); err != nil {
		t.Fatalf("failing extra provider config aborted the snippet: %v", err)
	}
	if err := run(t, "OpenClaw config patched"); err == nil {
		t.Fatal("failing base provider config must still fail the snippet")
	}
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func assertContains(t *testing.T, s, substr, desc string) {
	t.Helper()
	if !strings.Contains(s, substr) {
		t.Errorf("expected script to contain %s\nwanted: %q", desc, substr)
	}
}

func assertNotContains(t *testing.T, s, substr, desc string) {
	t.Helper()
	if strings.Contains(s, substr) {
		t.Errorf("expected script NOT to contain %s\nfound: %q", desc, substr)
	}
}

func TestDaytonaVerifyOpenClawExactVersion(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	for _, version := range []string{cliversion.OpenClawVersion, "2026.9.40", "", "OpenClaw " + cliversion.OpenClawVersion} {
		t.Run(version, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "node"), []byte("#!/bin/sh\nprintf '%s' \"$PACKAGE_TEST_VERSION\"\n"), 0755); err != nil {
				t.Fatal(err)
			}
			// Replace the fixed runtime PATH so this test needs no sandbox filesystem or ports.
			script := daytonaVerifyOpenClawCommand(cliversion.OpenClawVersion)
			script = strings.Replace(script, `export PATH="$HOME/.local/bin:/usr/local/share/nvm/current/bin:$PATH"`, "", 1)
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "PACKAGE_TEST_VERSION="+version)
			out, err := cmd.CombinedOutput()
			if (err == nil) != (version == cliversion.OpenClawVersion) {
				t.Fatalf("version %q: %v: %s", version, err, out)
			}
		})
	}
}

func TestDaytonaOpenClawLockedInstall(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not in PATH")
	}
	// Resolve the executable because a version-manager shim may depend on HOME or PATH.
	nodePath, err := exec.Command("node", "-p", "process.execPath").Output()
	if err != nil {
		t.Fatal(err)
	}
	node := strings.TrimSpace(string(nodePath))
	for _, tc := range []struct {
		version string
		marker  bool
		lock    string // "embedded", "changed" or "" (absent)
	}{
		{"", false, ""},
		{cliversion.OpenClawVersion, true, "embedded"},
		{cliversion.OpenClawVersion, true, ""},
		{cliversion.OpenClawVersion, true, "changed"},
		{cliversion.OpenClawVersion, false, "embedded"},
		{"2026.9.40", true, "embedded"},
	} {
		version := tc.version
		t.Run(fmt.Sprintf("installed-%s-marker=%v-lock=%s", version, tc.marker, tc.lock), func(t *testing.T) {
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(home, "nvm", "current", "bin")
			runtimeDir := filepath.Join(home, ".local", "lib", "openclaw-runtime")
			pkgDir := filepath.Join(runtimeDir, "node_modules", "openclaw")
			for _, dir := range []string{bin, pkgDir} {
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			write := func(path, content string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(path, []byte(content), mode); err != nil {
					t.Fatal(err)
				}
			}
			if version != "" {
				write(filepath.Join(pkgDir, "package.json"), `{"version":"`+version+`"}`, 0644)
			}
			marker := filepath.Join(runtimeDir, cliversion.OpenClawInstallMarker)
			if tc.marker {
				write(marker, cliversion.OpenClawLockSHA256()+"\n", 0644)
			}
			switch tc.lock {
			case "embedded":
				write(filepath.Join(runtimeDir, "package-lock.json"), string(cliversion.OpenClawPackageLock), 0644)
			case "changed":
				write(filepath.Join(runtimeDir, "package-lock.json"), string(cliversion.OpenClawPackageLock)+"\n", 0644)
			}
			if err := os.Symlink(node, filepath.Join(bin, "node")); err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(bin, "id"), "#!/bin/sh\necho daytona\n", 0755)
			write(filepath.Join(bin, "npm"), `#!/bin/sh
set -eu
printf '%s\n' "$*" "$PWD" > "$HOME/npm-args"
mkdir -p node_modules/openclaw node_modules/.bin
printf '{"version":"`+cliversion.OpenClawVersion+`"}' > node_modules/openclaw/package.json
touch node_modules/openclaw/openclaw.mjs
ln -sf ../openclaw/openclaw.mjs node_modules/.bin/openclaw
`, 0755)
			// Run the same generated installer synchronously under a temporary sandbox home.
			script := daytonaStartOpenClawInstallCommand(cliversion.OpenClawVersion)
			script = strings.NewReplacer(
				"/home/daytona", home,
				"/usr/local/share/nvm", filepath.Join(home, "nvm"),
				"/tmp/openclaw-install", filepath.Join(home, "openclaw-install"),
				"setsid nohup bash -c", "bash -c",
				`> "$LOG" 2>&1 </dev/null &`, `> "$LOG" 2>&1 </dev/null`,
			).Replace(script)
			out, err := exec.Command("bash", "-c", script).CombinedOutput()
			status, _ := os.ReadFile(filepath.Join(home, "openclaw-install.status"))
			if err != nil || string(status) != "ok\n" {
				log, _ := os.ReadFile(filepath.Join(home, "openclaw-install.log"))
				t.Fatalf("install: %v, status %q: %s\n%s", err, status, out, log)
			}
			args, err := os.ReadFile(filepath.Join(home, "npm-args"))
			if version == cliversion.OpenClawVersion && tc.marker && tc.lock == "embedded" {
				if !os.IsNotExist(err) {
					t.Fatalf("exact version with install marker and embedded lock must skip npm: %s, %v", args, err)
				}
				return
			}
			// A matching package.json without the marker or the embedded lock is redone.
			if got, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(got)) != cliversion.OpenClawLockSHA256() {
				t.Fatalf("install marker = %q, %v", got, err)
			}
			if err != nil || string(args) != "ci --no-audit --no-fund\n"+runtimeDir+"\n" {
				t.Fatalf("npm invocation: %q, %v", args, err)
			}
			for name, want := range map[string][]byte{"package.json": cliversion.OpenClawPackageJSON, "package-lock.json": cliversion.OpenClawPackageLock} {
				got, err := os.ReadFile(filepath.Join(runtimeDir, name))
				if err != nil || string(got) != string(want) {
					t.Fatalf("%s differs from embedded file: %v", name, err)
				}
			}
			if target, err := filepath.EvalSymlinks(filepath.Join(home, ".local", "bin", "openclaw")); err != nil || target != filepath.Join(pkgDir, "openclaw.mjs") {
				t.Fatalf("openclaw link target = %q, %v", target, err)
			}
		})
	}
}
