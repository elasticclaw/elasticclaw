package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// writeCheckpointBlob stores data in the hub checkpoint blob store and
// returns its sha256.
func writeCheckpointBlob(t *testing.T, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	path := checkpointBlobPath(sha)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("make blob directory: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	return sha
}

// stageReadyCheckpoint stores files as the ready checkpoint "restore" of claw
// "claw" and marks it pending restore.
func stageReadyCheckpoint(t *testing.T, s *Server, files map[string]string) {
	t.Helper()
	var tree []types.CheckpointFile
	for path, content := range files {
		tree = append(tree, types.CheckpointFile{Path: path, SHA256: writeCheckpointBlob(t, []byte(content)), Size: int64(len(content)), Mode: 0o644})
	}
	data, err := json.Marshal(tree)
	if err != nil {
		t.Fatal(err)
	}
	rootSHA := writeCheckpointBlob(t, data)
	if err := s.insertCheckpoint("restore", "tenant", "claw", "manual", "hub", "test", "instance"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE claw_checkpoints SET status='ready', root_tree_sha256=? WHERE id='restore'`, rootSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE claws SET restore_checkpoint_id='restore' WHERE id='claw'`); err != nil {
		t.Fatal(err)
	}
}

func readJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return v
}

// seededModelRuntime returns agents.defaults.models[id].agentRuntime.id.
func seededModelRuntime(cfg map[string]any, id string) string {
	agents, _ := cfg["agents"].(map[string]any)
	defaults, _ := agents["defaults"].(map[string]any)
	models, _ := defaults["models"].(map[string]any)
	entry, _ := models[id].(map[string]any)
	runtime, _ := entry["agentRuntime"].(map[string]any)
	runtimeID, _ := runtime["id"].(string)
	return runtimeID
}

// staleCheckpointOpenClawJSON predates the multi-provider registration: no
// seeded openai/gpt-5.5 entry.
const staleCheckpointOpenClawJSON = `{
  "agents": {"defaults": {"model": "anthropic/claude-sonnet-4-6", "models": {"anthropic/claude-sonnet-4-6": {}}}},
  "gateway": {"bind": "loopback", "port": 18789},
  "checkpointMarker": true
}`

// staleCheckpointAuthProfiles carries a legacy openai profile the extra auth
// block must strip again.
const staleCheckpointAuthProfiles = `{
  "profiles": {
    "openai:stale": {"provider": "openai", "type": "api_key"},
    "anthropic:default": {"provider": "anthropic", "type": "api_key"}
  },
  "order": {"openai": ["openai:stale"]}
}`

// TestCheckpointRestoreReappliesExtraProviders restores a checkpoint older
// than a multi-provider claw's registration through the real checkpoint
// writer, with each hub-restoring path's remote layout and reapply command,
// and proves the seeded openai/gpt-5.5 entry and the openai profile survive
// the overlay.
func TestCheckpointRestoreReappliesExtraProviders(t *testing.T) {
	requireBashAndPython(t)
	keys := multiProviderKeys()
	const seeded = "openai/gpt-5.5"
	b := buildOpenClawLLMBootstrap(keys, "anthropic-main", "anthropic/claude-sonnet-4-6", []string{"anthropic", "openai"}, []string{"anthropic/claude-haiku-4-5", seeded})
	extraConfig := buildOpenClawExtraProviderConfig([]string{seeded})
	extraAuth := buildOpenClawExtraAPIKeyAuthSyncShell(keys, "", []string{"openai"})
	if b.RestoreReapply != extraConfig+"\n"+extraAuth {
		t.Fatalf("RestoreReapply is not the extra config + extra auth snippets:\n%s", b.RestoreReapply)
	}
	if !strings.HasPrefix(b.ProviderConfig, extraConfig) || !strings.HasPrefix(b.APIKeyAuthSync, extraAuth) {
		t.Fatal("RestoreReapply snippets differ from the bootstrap extras")
	}
	llmKeyEnv := buildLLMKeyEnv(keys, "anthropic-main")
	basePath := os.Getenv("PATH")

	cases := []struct {
		name string
		// home and workspace are the restoreRemotePath layout of the path's
		// restore helper; vmPath maps a remote path into the fake VM home.
		home, workspace string
		vmPath          func(vm, remote string) string
		// bin is where openclaw lives relative to HOME, path the PATH the
		// reapply command starts from, shell the path's reapply command.
		bin   string
		path  func(vm string) string
		shell func(script string) string
	}{
		{
			name: "daytona", home: "/home/daytona", workspace: "/home/daytona/.openclaw/workspace",
			vmPath: func(vm, remote string) string { return filepath.Join(vm, strings.TrimPrefix(remote, "/home/daytona")) },
			// The hub-run Daytona prefix pins HOME=/home/daytona and the nvm
			// PATH; the test supplies both through the command env instead.
			bin:   "bin",
			path:  func(vm string) string { return filepath.Join(vm, "bin") + ":" + basePath },
			shell: func(script string) string { return llmKeyEnv + script },
		},
		{
			name: "exedev", home: ".", workspace: ".openclaw/workspace",
			vmPath: func(vm, remote string) string { return filepath.Join(vm, remote) },
			bin:    ".local/bin",
			path:   func(string) string { return basePath },
			shell:  func(script string) string { return bridgeOpenClawShell(llmKeyEnv, script) },
		},
		{
			name: "replicated", home: ".", workspace: ".openclaw/workspace",
			vmPath: func(vm, remote string) string { return filepath.Join(vm, remote) },
			bin:    ".local/bin",
			path:   func(string) string { return basePath },
			shell:  func(script string) string { return bridgeOpenClawShell(llmKeyEnv, script) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir()) // hub checkpoint blob store
			s := newCheckpointCompletionTestServer(t)
			vm := t.TempDir()
			bin := filepath.Join(vm, tc.bin)
			if err := os.MkdirAll(bin, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "openclaw"), []byte(failingPasteOpenClaw), 0o755); err != nil {
				t.Fatal(err)
			}
			runVM := func(script string) error {
				cmd := exec.Command("bash", "-c", tc.shell(script))
				cmd.Env = append(os.Environ(), "HOME="+vm, "PATH="+tc.path(vm), "FAIL_PROVIDER=")
				out, err := cmd.CombinedOutput()
				if err != nil {
					return errors.New(err.Error() + ": " + string(out))
				}
				return nil
			}
			openclawJSON := filepath.Join(vm, ".openclaw", "openclaw.json")
			authProfiles := filepath.Join(vm, ".openclaw", "agents", "main", "agent", "auth-profiles.json")
			pastedOpenAI := filepath.Join(vm, "pasted-openai")

			// Bootstrap registers the providers before the hub restores.
			if err := runVM(b.ProviderConfig); err != nil {
				t.Fatalf("bootstrap provider config: %v", err)
			}
			if err := runVM(b.APIKeyAuthSync); err != nil {
				t.Fatalf("bootstrap api key auth sync: %v", err)
			}
			if got := seededModelRuntime(readJSONFile(t, openclawJSON), seeded); got != "openclaw" {
				t.Fatalf("bootstrap did not seed %s: %q", seeded, got)
			}
			if err := os.Remove(pastedOpenAI); err != nil {
				t.Fatalf("bootstrap did not paste the openai key: %v", err)
			}

			stageReadyCheckpoint(t, s, map[string]string{
				".openclaw/openclaw.json":                        staleCheckpointOpenClawJSON,
				".openclaw/agents/main/agent/auth-profiles.json": staleCheckpointAuthProfiles,
				"workspace/notes.md":                             "notes",
			})
			restore := func() (string, error) {
				id := s.pendingRestoreCheckpoint("claw")
				files, err := s.restoreCheckpointFiles(id)
				if err != nil {
					return "", err
				}
				if err := s.restoreCheckpointFilesTo(context.Background(), "claw", id, files, func(path string) string {
					return restoreRemotePath(path, tc.home, tc.workspace)
				}, 1, func(_ context.Context, remote string, data []byte) error {
					local := tc.vmPath(vm, remote)
					if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
						return err
					}
					return os.WriteFile(local, data, 0o644)
				}); err != nil {
					return "", err
				}
				s.markRestoreApplied("claw", id)
				// The overlay alone drops the registration (the bug).
				if got := seededModelRuntime(readJSONFile(t, openclawJSON), seeded); got != "" {
					t.Errorf("stale checkpoint did not overwrite openclaw.json: %s runtime %q", seeded, got)
				}
				return id, nil
			}
			ran := false
			if err := s.restoreCheckpointThenReapply("claw", b.RestoreReapply, restore, func(script string) error {
				ran = true
				return runVM(script)
			}); err != nil {
				t.Fatalf("restore: %v", err)
			}
			if !ran {
				t.Fatal("reapply did not run after the restore")
			}

			cfg := readJSONFile(t, openclawJSON)
			if got := seededModelRuntime(cfg, seeded); got != "openclaw" {
				t.Fatalf("%s did not survive the restore: runtime %q", seeded, got)
			}
			if _, ok := cfg["agents"].(map[string]any)["defaults"].(map[string]any)["models"].(map[string]any)["openai/*"]; ok {
				t.Fatal("reapply wrote the openai/* wildcard")
			}
			if cfg["checkpointMarker"] != true {
				t.Fatal("reapply dropped restored openclaw.json content")
			}
			if model := cfg["agents"].(map[string]any)["defaults"].(map[string]any)["model"]; model != "anthropic/claude-sonnet-4-6" {
				t.Fatalf("reapply changed the restored default model: %v", model)
			}
			// Legacy anthropic and openai profiles from the stale checkpoint are cleared
			// (OpenClaw refuses auth operations while they remain); the file goes away
			// once nothing else is left in it.
			if _, err := os.Stat(authProfiles); err == nil {
				profiles, _ := readJSONFile(t, authProfiles)["profiles"].(map[string]any)
				for name, entry := range profiles {
					if p, _ := entry.(map[string]any); p["provider"] == "openai" || p["provider"] == "anthropic" {
						t.Fatalf("legacy profile %q survived the reapply", name)
					}
				}
			}
			if pasted, _ := os.ReadFile(pastedOpenAI); strings.TrimSpace(string(pasted)) != "sk-test-openai" {
				t.Fatalf("openai key not pasted again after the restore: %q", pasted)
			}
			if notes, _ := os.ReadFile(filepath.Join(vm, ".openclaw", "workspace", "notes.md")); string(notes) != "notes" {
				t.Fatalf("workspace file not restored: %q", notes)
			}
			if s.pendingRestoreCheckpoint("claw") != "" {
				t.Fatal("restore not marked applied")
			}
		})
	}
}

// TestCheckpointRestoreSingleProviderUnchanged pins that single-provider
// claws get no reapply step: the bundle has none and the wrapper only runs
// the restore.
func TestCheckpointRestoreSingleProviderUnchanged(t *testing.T) {
	for _, fx := range bootstrapGoldenFixtures() {
		for _, providers := range fx.providers {
			if got := buildOpenClawLLMBootstrap(fx.keys, fx.keyName, fx.defaultModel, providers, nil).RestoreReapply; got != "" {
				t.Errorf("%s with providers %q: RestoreReapply = %q, want empty", fx.name, providers, got)
			}
		}
	}

	s := newCheckpointCompletionTestServer(t)
	t.Setenv("HOME", t.TempDir())
	stageReadyCheckpoint(t, s, map[string]string{".openclaw/openclaw.json": staleCheckpointOpenClawJSON})
	restored := 0
	if err := s.restoreCheckpointThenReapply("claw", "", func() (string, error) {
		restored++
		return "cp-1", nil
	}, func(string) error {
		t.Fatal("single-provider claw ran a reapply step")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if restored != 1 {
		t.Fatalf("restore ran %d times, want 1", restored)
	}
}

func TestCheckpointRestoreThenReapplyGating(t *testing.T) {
	const reapply = "echo reapply"
	t.Run("no pending checkpoint", func(t *testing.T) {
		s := newCheckpointCompletionTestServer(t)
		if err := s.restoreCheckpointThenReapply("claw", reapply, func() (string, error) { return "", nil }, func(string) error {
			t.Fatal("reapply ran without a restored checkpoint")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("checkpoint claimed after provisioning started is reapplied", func(t *testing.T) {
		// Nothing is pending when the wrapper starts; restore then finds and
		// applies a checkpoint claimed in between, so reapply must still run.
		s := newCheckpointCompletionTestServer(t)
		t.Setenv("HOME", t.TempDir())
		got := ""
		if err := s.restoreCheckpointThenReapply("claw", reapply, func() (string, error) {
			stageReadyCheckpoint(t, s, map[string]string{"workspace/a": "a"})
			id := s.pendingRestoreCheckpoint("claw")
			if id == "" {
				t.Fatal("staged checkpoint is not pending")
			}
			s.markRestoreApplied("claw", id)
			return id, nil
		}, func(script string) error {
			got = script
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got != reapply {
			t.Fatalf("reapply script = %q, want %q", got, reapply)
		}
	})
	t.Run("restore failure skips reapply", func(t *testing.T) {
		s := newCheckpointCompletionTestServer(t)
		restoreErr := errors.New("write failed")
		err := s.restoreCheckpointThenReapply("claw", reapply, func() (string, error) { return "", restoreErr }, func(string) error {
			t.Fatal("reapply ran after a failed restore")
			return nil
		})
		if !errors.Is(err, restoreErr) {
			t.Fatalf("err = %v, want the restore error", err)
		}
	})
	t.Run("reapply failure is non-fatal", func(t *testing.T) {
		s := newCheckpointCompletionTestServer(t)
		got := ""
		if err := s.restoreCheckpointThenReapply("claw", reapply, func() (string, error) { return "cp-1", nil }, func(script string) error {
			got = script
			return errors.New("ssh down")
		}); err != nil {
			t.Fatalf("reapply failure aborted the restore: %v", err)
		}
		if got != reapply {
			t.Fatalf("reapply script = %q, want %q", got, reapply)
		}
	})
}
