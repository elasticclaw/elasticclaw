package hub

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	"gopkg.in/yaml.v3"
)

// Creation-path tests for claws.llm_providers (04-test-plan T-A3.6, T-A3.7).
// Every path runs while another goroutine keeps taking s.mu, so a caller that
// derives the set or publishes warnings with s.mu held deadlocks here instead
// of in production.

const llmProvUnusableOpenAIWarning = `[hub] Model provider "openai" from the workflow is not set up in this agent: its LLM key has no API key.`

const llmProvOpenAIStagePipelineYAML = `stages:
  - id: plan
    entry: true
  - id: implement
    model: openai/gpt-5.5
  - id: merged
    terminal: true
    triggers:
      - pr_merged: {}
`

const llmProvOpenAIStageWorkflowV2 = `schema_version: 2
name: providers-v2
enabled: true
initial_state: plan
states:
  plan:
    phase: plan
  implement:
    phase: build
    model: openai/gpt-5.5
  merged:
    phase: done
    terminal: true
`

const llmProvWorkspaceV2 = `schema_version: 2
name: providers-workspace
execution:
  provider: noop
`

// llmProvUnusableOpenAIKeys: anthropic is the default (initial) key; the only
// openai entry has an auth profile but no API key, so openai is stored but not
// registered.
func llmProvUnusableOpenAIKeys() types.LLMKeysList {
	return types.LLMKeysList{
		llmProvAnthropicKey(true),
		{Name: "openai-profile-alias", Provider: "openai", AuthProfile: "openai-profile"},
	}
}

// runWithHubLockContention runs create while a writer keeps cycling s.mu and
// a reader keeps reading s.hubCfg under it. A creation path that re-enters
// s.mu (RLock while a writer waits) or publishes under it never returns.
func runWithHubLockContention(t *testing.T, s *Server, create func() error) error {
	t.Helper()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			s.mu.Lock()
			time.Sleep(20 * time.Microsecond)
			s.mu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			s.mu.RLock()
			_ = len(s.hubCfg.LLMKeys)
			s.mu.RUnlock()
		}
	}()
	done := make(chan error, 1)
	go func() { done <- create() }()
	select {
	case err := <-done:
		close(stop)
		wg.Wait()
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("claw creation deadlocked against a concurrent s.mu writer: a caller holds s.mu while deriving llm_providers or publishing warnings")
		return nil
	}
}

func llmProvClawProviders(t *testing.T, db *sql.DB, clawID string) sql.NullString {
	t.Helper()
	var providers sql.NullString
	if err := db.QueryRow(`SELECT llm_providers FROM claws WHERE id=?`, clawID).Scan(&providers); err != nil {
		t.Fatalf("read llm_providers of %s: %v", clawID, err)
	}
	return providers
}

func llmProvHubNotices(t *testing.T, db *sql.DB, clawID string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT content FROM messages WHERE claw_id=? AND role='hub' ORDER BY created_at`, clawID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var notices []string
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			t.Fatal(err)
		}
		notices = append(notices, content)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return notices
}

func llmProvProviderNotices(notices []string) []string {
	var out []string
	for _, n := range notices {
		if strings.Contains(n, "Model provider") {
			out = append(out, n)
		}
	}
	return out
}

// seedLLMProvQueue fills the global group (limit 2) with one active claw and
// one older pending claw, so a new claw is queued and never provisioned.
func seedLLMProvQueue(t *testing.T, db *sql.DB) {
	t.Helper()
	created := time.Now().UTC()
	insertQueueTestClaw(t, db, "active001", "connected", "global", created)
	insertQueueTestClaw(t, db, "oldest001", "pending", "global", created.Add(-time.Minute))
}

// drainLLMProvQueue waits for the promotion the creator started (it promotes
// the older claw) and for that promotion goroutine to return, so nothing uses
// the database after cleanup.
func drainLLMProvQueue(t *testing.T, s *Server, db *sql.DB) {
	t.Helper()
	waitForQueueTestPromotion(t, db, "oldest001")
	s.promoteMu.Lock()
	defer s.promoteMu.Unlock()
}

// T-A3.7 (+ T-A3.6 for the warning): each INSERT path writes the column,
// publishes the warning once and still creates the claw.
func TestCreationPathsStoreLLMProviders(t *testing.T) {
	shortcut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":1,"name":"Providers story"}`))
	}))
	defer shortcut.Close()

	v1Stages := func(t *testing.T) []types.WorkflowStage {
		t.Helper()
		var parsed struct {
			Stages []types.WorkflowStage `yaml:"stages"`
		}
		if err := yaml.Unmarshal([]byte(llmProvOpenAIStagePipelineYAML), &parsed); err != nil {
			t.Fatal(err)
		}
		return parsed.Stages
	}

	for _, tc := range []struct {
		name        string
		integration string
		create      func(t *testing.T, s *Server, factory *types.FactoryConfig) error
	}{
		{"workflow v1 stages", "", func(t *testing.T, s *Server, _ *types.FactoryConfig) error {
			workspace := &types.WorkspaceConfig{Name: "providers-workspace", Files: map[string]string{"README.md": "providers"}}
			workflow := &types.WorkflowConfig{Name: "providers-v1", Provider: "noop", Stages: v1Stages(t)}
			_, pending, err := s.createClawFromWorkflowWithOptions(workspace, workflow, workflowCreateOptions{})
			if err == nil && !pending {
				t.Error("workflow claw was not queued")
			}
			return err
		}},
		{"workflow v1 pipeline yaml", "", func(t *testing.T, s *Server, _ *types.FactoryConfig) error {
			workspace := &types.WorkspaceConfig{Name: "providers-workspace", Files: map[string]string{"README.md": "providers"}}
			workflow := &types.WorkflowConfig{Name: "providers-v1-yaml", Provider: "noop", PipelineYAML: llmProvOpenAIStagePipelineYAML}
			_, _, err := s.createClawFromWorkflowWithOptions(workspace, workflow, workflowCreateOptions{})
			return err
		}},
		{"workflow v2", "", func(t *testing.T, s *Server, _ *types.FactoryConfig) error {
			workspace := &types.WorkspaceConfig{Name: "providers-workspace", Files: map[string]string{"elasticclaw-config.yaml": llmProvWorkspaceV2}}
			workflow := &types.WorkflowConfig{Name: "providers-v2", RawConfig: llmProvOpenAIStageWorkflowV2}
			_, _, err := s.createClawFromWorkflowWithOptions(workspace, workflow, workflowCreateOptions{})
			return err
		}},
		{"factory", "", func(t *testing.T, s *Server, factory *types.FactoryConfig) error {
			_, _, err := s.createClawFromFactory(factory, "", map[string]string{"task": "Providers"}, nil, "manual trigger")
			return err
		}},
		{"external webhook", "", func(t *testing.T, s *Server, factory *types.FactoryConfig) error {
			_, err := s.createClawForExternalEvent(factory, externalWebhookPayload{EventType: "released"}, "trigger-1")
			return err
		}},
		{"github issue", "github-issues", func(t *testing.T, s *Server, factory *types.FactoryConfig) error {
			var payload githubIssuesWebhookPayload
			payload.Repository.FullName = "acme/app"
			payload.Issue.Number = 7
			return s.createClawForGitHubIssue(factory, payload, "webhook")
		}},
		{"github pr webhook", "github", func(t *testing.T, s *Server, factory *types.FactoryConfig) error {
			var payload githubPRPayload
			payload.Number = 8
			payload.Repository.FullName = "acme/app"
			payload.PullRequest.HTMLURL = "https://github.com/acme/app/pull/8"
			return s.createClawForGitHubPR(factory, payload, "webhook")
		}},
		{"shortcut", "shortcut", func(t *testing.T, s *Server, factory *types.FactoryConfig) error {
			s.shortcutBaseURL = shortcut.URL
			return s.createClawForShortcutStory(factory, shortcutAction{ID: 1, Name: "Providers story"}, "1", "token", "webhook")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ELASTICCLAW_NOOP_PROVIDER", "1")
			t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
			factory := taskRunLifecycleFactoryConfig("providers-factory", tc.integration)
			factory.PipelineYAML = llmProvOpenAIStagePipelineYAML
			s, db := newReaperTestServer(t, &types.HubConfig{
				ConcurrencyGroups: []*types.ConcurrencyGroup{{Name: "global", Limit: 2}},
				Providers:         map[string]types.ProviderConfig{"noop": {Type: "noop"}},
				Factories:         []*types.FactoryConfig{factory},
				LLMKeys:           llmProvUnusableOpenAIKeys(),
			})
			seedLLMProvQueue(t, db)
			if err := runWithHubLockContention(t, s, func() error { return tc.create(t, s, factory) }); err != nil {
				t.Fatalf("create: %v", err)
			}
			drainLLMProvQueue(t, s, db)
			var id, status string
			if err := db.QueryRow(`SELECT id, status FROM claws WHERE id NOT IN ('active001','oldest001')`).Scan(&id, &status); err != nil {
				t.Fatalf("claw was not created despite the provider warning: %v", err)
			}
			if status != "pending" {
				t.Fatalf("claw status=%q, want pending", status)
			}
			if got := llmProvClawProviders(t, db, id); !got.Valid || got.String != `["anthropic","openai"]` {
				t.Fatalf("llm_providers = %+v, want [\"anthropic\",\"openai\"]", got)
			}
			// T-B2.4: the same INSERT writes the exact stage ids.
			if got := readStageModelRow(t, db, id).StageModels; !got.Valid || got.String != `["openai/gpt-5.5"]` {
				t.Fatalf("stage_models = %+v, want [\"openai/gpt-5.5\"]", got)
			}
			notices := llmProvProviderNotices(llmProvHubNotices(t, db, id))
			if len(notices) != 1 || notices[0] != llmProvUnusableOpenAIWarning {
				t.Fatalf("provider notices = %q, want exactly [%q]", notices, llmProvUnusableOpenAIWarning)
			}
			assertLLMProviderWarningIsSafe(t, notices[0], llmProvUnusableOpenAIKeys())
		})
	}
}

// T-A3.6: the workflow path end to end, reading the notice back as the
// dashboard does (a persisted hub message for the claw).
func TestWorkflowCreationPublishesLLMProviderWarnings(t *testing.T) {
	t.Setenv("ELASTICCLAW_NOOP_PROVIDER", "1")
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	s, db := newReaperTestServer(t, &types.HubConfig{
		ConcurrencyGroups: []*types.ConcurrencyGroup{{Name: "global", Limit: 2}},
		Providers:         map[string]types.ProviderConfig{"noop": {Type: "noop"}},
		LLMKeys:           llmProvUnusableOpenAIKeys(),
	})
	seedLLMProvQueue(t, db)
	model := "openai/gpt-5.5"
	workspace := &types.WorkspaceConfig{Name: "providers-workspace", Files: map[string]string{"README.md": "providers"}}
	workflow := &types.WorkflowConfig{Name: "providers-v1", Provider: "noop", Stages: []types.WorkflowStage{
		{ID: "plan", Entry: true},
		{ID: "implement", Model: &model},
		{ID: "merged", Terminal: true},
	}}
	var id string
	if err := runWithHubLockContention(t, s, func() error {
		var err error
		id, _, err = s.createClawFromWorkflowWithOptions(workspace, workflow, workflowCreateOptions{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	drainLLMProvQueue(t, s, db)
	if got := queueTestStatus(t, db, id); got != "pending" {
		t.Fatalf("claw status=%q, want pending", got)
	}
	providers := llmProvClawProviders(t, db, id)
	if !providers.Valid || !strings.Contains(providers.String, `"openai"`) {
		t.Fatalf("llm_providers = %+v, want it to contain openai", providers)
	}
	notices := llmProvHubNotices(t, db, id)
	if len(notices) != 1 || notices[0] != llmProvUnusableOpenAIWarning {
		t.Fatalf("hub notices = %q, want exactly [%q]", notices, llmProvUnusableOpenAIWarning)
	}
	assertLLMProviderWarningIsSafe(t, notices[0], llmProvUnusableOpenAIKeys())
}

// Invariant: claws.llm_providers is the snapshot taken at creation. A workflow
// edit affects only claws created afterwards; re-provisioning or restoring an
// existing claw reads the stored set and builds the same bootstrap.
func TestWorkflowEditAffectsOnlyFutureClaws(t *testing.T) {
	t.Setenv("ELASTICCLAW_NOOP_PROVIDER", "1")
	t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
	keys := types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}
	s, db := newReaperTestServer(t, &types.HubConfig{
		ConcurrencyGroups: []*types.ConcurrencyGroup{{Name: "global", Limit: 2}},
		Providers:         map[string]types.ProviderConfig{"noop": {Type: "noop"}, "docker": {}},
		LLMKeys:           keys,
		ClawToken:         "claw-token",
		URL:               "http://localhost:8080",
	})
	seedLLMProvQueue(t, db)
	workspace := &types.WorkspaceConfig{Name: "providers-workspace", Files: map[string]string{"README.md": "providers"}}
	workflow := &types.WorkflowConfig{Name: "providers-v1", Provider: "noop", Stages: []types.WorkflowStage{
		{ID: "plan", Entry: true},
		{ID: "implement"},
		{ID: "merged", Terminal: true},
	}}
	existing, _, err := s.createClawFromWorkflowWithOptions(workspace, workflow, workflowCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	before := llmProvClawProviders(t, db, existing)
	if !before.Valid || before.String != `["anthropic"]` {
		t.Fatalf("llm_providers at creation = %+v, want [\"anthropic\"]", before)
	}

	// The workflow now moves a stage to OpenAI.
	model := "openai/gpt-5.5"
	workflow.Stages[1].Model = &model
	future, _, err := s.createClawFromWorkflowWithOptions(workspace, workflow, workflowCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	drainLLMProvQueue(t, s, db)
	if got := llmProvClawProviders(t, db, future); !got.Valid || got.String != `["anthropic","openai"]` {
		t.Fatalf("claw created after the edit: llm_providers = %+v, want both providers", got)
	}

	// Re-provision (the restore and retry path) the claw created before the edit.
	if _, err := db.Exec(`UPDATE claws SET provider='docker', template_files='{}' WHERE id=?`, existing); err != nil {
		t.Fatal(err)
	}
	env := captureDockerEnv(t)
	s.provisionStoredClaw(existing)
	got := env()
	if got == nil {
		t.Fatal("re-provisioning did not reach Docker container creation")
	}
	want := buildOpenClawLLMBootstrap(keys, "", got["OPENCLAW_DEFAULT_MODEL"], []string{"anthropic"}, nil)
	if got["ELASTICCLAW_PROVIDER_CONFIG"] != want.ProviderConfig || got["ELASTICCLAW_API_KEY_AUTH_SYNC"] != want.APIKeyAuthSync {
		t.Fatal("re-provisioning built a different bootstrap than the creation-time set")
	}
	if strings.Contains(got["ELASTICCLAW_API_KEY_AUTH_SYNC"], "openai:default") {
		t.Fatal("re-provisioning registered openai from the edited workflow")
	}
	if after := llmProvClawProviders(t, db, existing); after != before {
		t.Fatalf("llm_providers after re-provisioning = %+v, want the creation snapshot %+v", after, before)
	}
}

// T-A3.7, POST /api/claws: no workflow, so the stored set is the initial
// provider alone, or NULL when nothing is derivable; never a warning.
func TestCreateClawAPIStoresLLMProviders(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys types.LLMKeysList
		body string
		want sql.NullString
	}{
		{"default anthropic key", llmProvUnusableOpenAIKeys(), `{"name":"api-claw","provider":"noop"}`, sql.NullString{String: `["anthropic"]`, Valid: true}},
		{"named openai key", types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)},
			`{"name":"api-claw","provider":"noop","llm_key":"openai-team-alias"}`, sql.NullString{String: `["openai"]`, Valid: true}},
		{"explicit model of another provider", types.LLMKeysList{llmProvAnthropicKey(true)},
			`{"name":"api-claw","provider":"noop","default_model":"openai/gpt-5.5"}`, sql.NullString{String: `["openai"]`, Valid: true}},
		{"no keys and no model", nil, `{"name":"api-claw","provider":"noop"}`, sql.NullString{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ELASTICCLAW_NOOP_PROVIDER", "1")
			t.Setenv("ELASTICCLAW_HUB_CONFIG", t.TempDir()+"/hub.yaml")
			s, db := newReaperTestServer(t, &types.HubConfig{
				Providers: map[string]types.ProviderConfig{"noop": {Type: "noop"}},
				LLMKeys:   tc.keys,
			})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/claws", strings.NewReader(tc.body))
			if err := runWithHubLockContention(t, s, func() error {
				s.handleCreateClaw(rec, req, "tenant")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var id string
			if err := db.QueryRow(`SELECT id FROM claws WHERE name='api-claw'`).Scan(&id); err != nil {
				t.Fatal(err)
			}
			// Let the noop provisioning goroutine finish before the DB closes.
			deadline := time.Now().Add(5 * time.Second)
			for queueTestStatus(t, db, id) != "connected" {
				if time.Now().After(deadline) {
					t.Fatalf("noop provisioning did not finish: status=%q", queueTestStatus(t, db, id))
				}
				time.Sleep(10 * time.Millisecond)
			}
			if got := llmProvClawProviders(t, db, id); got != tc.want {
				t.Fatalf("llm_providers = %+v, want %+v", got, tc.want)
			}
			// T-B2.4: no workflow, so no stage ids; "[]" (feature on), never NULL.
			if got := readStageModelRow(t, db, id).StageModels; !got.Valid || got.String != `[]` {
				t.Fatalf("stage_models = %+v, want []", got)
			}
			if notices := llmProvProviderNotices(llmProvHubNotices(t, db, id)); len(notices) != 0 {
				t.Fatalf("unexpected provider notices %q", notices)
			}
		})
	}
}
