package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// heredocBody returns the text between "<< 'TAG'\n" and the closing "\nTAG".
func heredocBody(t *testing.T, script, tag string) string {
	t.Helper()
	open := "<< '" + tag + "'\n"
	start := strings.Index(script, open)
	if start < 0 {
		t.Fatalf("heredoc %s not found", tag)
	}
	rest := script[start+len(open):]
	end := strings.Index(rest, "\n"+tag)
	if end < 0 {
		t.Fatalf("heredoc %s not terminated", tag)
	}
	return rest[:end+1]
}

func writeScript(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestGitHubCLIWrapperTargetRepoDetection(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	dir := t.TempDir()
	helper := filepath.Join(dir, "credentials")
	realGh := filepath.Join(dir, "real-gh")
	capture := filepath.Join(dir, "request")
	// The stub records one line per call (the requested path, empty when
	// unscoped) and rejects repos under deny/ like the hub's 403.
	writeScript(t, helper, `#!/bin/bash
path=""
while IFS= read -r line && [ -n "$line" ]; do
  case "$line" in path=*) path="${line#path=}" ;; esac
done
echo "$path" >> `+capture+`
case "$path" in deny/*) exit 0 ;; esac
echo password=tok
`)
	writeScript(t, realGh, "#!/bin/bash\nexit 0\n")

	wrapper := heredocBody(t, buildGitHubCLIWrapperInstallScript("https://hub.example.com", "claw-123", "claw-token"), "GHEOF")
	wrapper = strings.ReplaceAll(wrapper, "/usr/local/bin/elasticclaw-git-credentials", helper)
	wrapper = strings.ReplaceAll(wrapper, "__ELASTICCLAW_REAL_GH__", realGh)
	wrapperPath := filepath.Join(dir, "gh")
	writeScript(t, wrapperPath, wrapper)

	tests := []struct {
		name string
		args []string
		want []string // requested paths in call order; "" means unscoped
	}{
		{"repo flag", []string{"pr", "view", "12", "-R", "acme/web"}, []string{"acme/web.git"}},
		{"repo flag equals", []string{"pr", "view", "12", "--repo=acme/web"}, []string{"acme/web.git"}},
		{"repo flag url", []string{"pr", "view", "12", "-R", "https://github.com/acme/web"}, []string{"acme/web.git"}},
		{"repo flag host prefix", []string{"pr", "view", "12", "-R", "github.com/acme/web"}, []string{"acme/web.git"}},
		{"repo flag beats positional", []string{"api", "repos/other/thing/pulls", "--repo", "acme/web"}, []string{"acme/web.git"}},
		{"repo flag after boolean short flag", []string{"pr", "merge", "7", "-m", "--repo=acme/web"}, []string{"acme/web.git"}},
		{"api actions path", []string{"api", "repos/acme/web/actions/runs/123/logs"}, []string{"acme/web.git"}},
		{"api leading slash", []string{"api", "/repos/acme/web/pulls"}, []string{"acme/web.git"}},
		{"api path with query", []string{"api", "repos/acme/web?per_page=1"}, []string{"acme/web.git"}},
		{"api non-repo path", []string{"api", "orgs/acme"}, []string{""}},
		{"github url", []string{"pr", "view", "https://github.com/acme/web/pull/7"}, []string{"acme/web.git"}},
		{"bare owner/repo", []string{"repo", "view", "acme/web.git"}, []string{"acme/web.git"}},
		{"body with slash", []string{"pr", "comment", "7", "--body", "CI fix pushed (3/3) see a/b"}, []string{""}},
		{"body before repo", []string{"pr", "comment", "7", "-b", "x/y", "-R", "acme/web"}, []string{"acme/web.git"}},
		{"title with owner/repo shape", []string{"pr", "create", "--title", "fix/thing", "--body", "b"}, []string{""}},
		{"branch flag", []string{"run", "list", "--branch", "fix/thing"}, []string{""}},
		{"jq filter", []string{"api", "repos/acme/web/pulls", "--jq", ".[] | a/b"}, []string{"acme/web.git"}},
		{"graphql", []string{"api", "graphql", "-f", "query=a/b"}, []string{""}},
		{"rejected guess falls back to unscoped", []string{"pr", "checkout", "deny/thing"}, []string{"deny/thing.git", ""}},
		{"no repo", []string{"auth", "status"}, []string{""}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(capture)
			cmd := exec.Command("bash", append([]string{wrapperPath}, tc.args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("wrapper failed: %v\n%s", err, out)
			}
			raw, err := os.ReadFile(capture)
			if err != nil {
				t.Fatalf("credential helper not called: %v", err)
			}
			got := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("requests = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDaytonaCredentialHelperRetryPolicy(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	tests := []struct {
		name      string
		statuses  []int
		wantCalls int32
		wantOK    bool
	}{
		{"403 fails fast", []int{403}, 1, false},
		{"401 fails fast", []int{401}, 1, false},
		{"503 then success retries", []int{503, 200}, 2, true},
		{"404 then success retries", []int{404, 200}, 2, true},
		{"persistent 503 gives up after 10", []int{503}, 10, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(calls.Add(1)) - 1
				status := tc.statuses[min(n, len(tc.statuses)-1)]
				if status != http.StatusOK {
					http.Error(w, "nope", status)
					return
				}
				_, _ = w.Write([]byte(`{"token":"ghs_test"}`))
			}))
			defer srv.Close()

			helper := heredocBody(t, buildDaytonaCredentialHelperScript(srv.URL+"/api/github/token/c?claw_token=x"), "CREDEOF")
			if !strings.Contains(helper, "sleep 3") {
				t.Fatal("helper no longer sleeps 3s between retries; update this test")
			}
			helper = strings.ReplaceAll(helper, "sleep 3", "sleep 0")
			path := filepath.Join(t.TempDir(), "helper")
			writeScript(t, path, helper)

			cmd := exec.Command("bash", path, "get")
			cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\npath=acme/web.git\n\n")
			out, err := cmd.CombinedOutput()
			if gotOK := err == nil && strings.Contains(string(out), "password=ghs_test"); gotOK != tc.wantOK {
				t.Fatalf("ok = %v, want %v (err=%v)\n%s", gotOK, tc.wantOK, err, out)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}
