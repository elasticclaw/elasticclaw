package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDockerGitHubCloneScriptReattachesRestoredRepoWithoutGitDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	origin := filepath.Join(root, "origin", "org", "repo.git")
	workspace := filepath.Join(root, "workspace")
	repo := filepath.Join(workspace, "repo")
	for _, dir := range []string{home, origin, repo} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitconfig := "[user]\n\tname = test\n\temail = test@example.com\n[credential]\n\thelper = store\n" +
		"[url \"file://" + filepath.Join(root, "origin") + "/\"]\n\tinsteadOf = https://github.com/\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(gitconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "HOME="+home, "GIT_CONFIG_NOSYSTEM=1")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(origin, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "tracked.txt"), []byte("upstream\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(origin, "add", ".")
	git(origin, "commit", "-q", "-m", "init")
	// The workspace root is a repository of its own; the restored checkout has no .git.
	git(workspace, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("restored edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bash", "-c", dockerGitHubCloneScript(workspace, []bootstrapRepoAccess{{Repo: "org/repo", Permissions: "write"}}))
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clone script failed: %v\n%s", err, out)
	}
	resolved, _ := filepath.EvalSymlinks(repo)
	if top := git(repo, "rev-parse", "--show-toplevel"); top != resolved {
		t.Fatalf("repo resolves to %q, want %q", top, resolved)
	}
	// Restored files are kept: the tracked edit shows as a change, not a reset.
	if got, _ := os.ReadFile(filepath.Join(repo, "tracked.txt")); string(got) != "restored edit\n" {
		t.Fatalf("restored edit should be kept, tracked.txt = %q", got)
	}
	if status := git(repo, "status", "--porcelain"); !strings.Contains(status, "M tracked.txt") {
		t.Fatalf("restored edit should show as a modification, status:\n%s", status)
	}
}
