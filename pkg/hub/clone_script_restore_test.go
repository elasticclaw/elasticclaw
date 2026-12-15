package hub

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// restoredRepoFixture builds a workspace that is itself a git repository and
// holds a "restored" checkout of org/repo without .git, as a checkpoint restore
// leaves it. Git in HOME rewrites https://github.com/ to a local origin.
func restoredRepoFixture(t *testing.T) (env []string, workspace string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	origin := filepath.Join(root, "origin", "org", "repo")
	workspace = filepath.Join(root, "workspace")
	for _, dir := range []string{home, origin, filepath.Join(workspace, "repo")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitconfig := "[user]\n\tname = test\n\temail = test@example.com\n[credential]\n\thelper = store\n" +
		"[url \"file://" + filepath.Join(root, "origin") + "/\"]\n\tinsteadOf = https://github.com/\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(gitconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	env = append(os.Environ(), "HOME="+home, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(origin, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "tracked.txt"), []byte("upstream\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(origin, "add", ".")
	run(origin, "commit", "-q", "-m", "init")
	run(workspace, "init", "-q", "-b", "main")
	for name, content := range map[string]string{"tracked.txt": "restored edit\n", "untracked.txt": "restored\n"} {
		if err := os.WriteFile(filepath.Join(workspace, "repo", name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return env, workspace
}

func gitOutput(t *testing.T, env []string, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func TestBuildGitHubCloneScriptReattachesRestoredRepoWithoutGitDir(t *testing.T) {
	env, workspace := restoredRepoFixture(t)
	script := "FAILED=0\n" + buildGitHubCloneScript([]types.GitHubRepoAccess{{Repo: "org/repo", Permissions: "write"}}) + "exit $FAILED\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir, cmd.Env = workspace, env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clone script failed: %v\n%s", err, out)
	}
	repo := filepath.Join(workspace, "repo")
	resolvedRepo, _ := filepath.EvalSymlinks(repo)
	if top := gitOutput(t, env, repo, "rev-parse", "--show-toplevel"); top != resolvedRepo {
		t.Fatalf("repo resolves to %q, want its own git dir %q", top, resolvedRepo)
	}
	if url := gitOutput(t, env, repo, "remote", "get-url", "origin"); !strings.HasSuffix(url, "/org/repo") {
		t.Fatalf("origin = %q", url)
	}
	// Restored files are kept: the tracked edit shows as a change, not a reset.
	if status := gitOutput(t, env, repo, "status", "--porcelain"); !strings.Contains(status, "M tracked.txt") || !strings.Contains(status, "?? untracked.txt") {
		t.Fatalf("restored files not preserved, status:\n%s", status)
	}
}

func TestBuildDaytonaGitHubCloneScriptReattachesRestoredRepoWithoutGitDir(t *testing.T) {
	script := buildDaytonaGitHubCloneScript([]types.GitHubRepoAccess{{Repo: "org/repo", Permissions: "write"}})
	if !strings.Contains(script, "[ ! -e 'repo'/.git ]") || !strings.Contains(script, "git clone --no-checkout") {
		t.Fatalf("daytona clone script should reattach a restored repo without .git:\n%s", script)
	}
}
