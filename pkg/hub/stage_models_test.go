package hub

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	"github.com/elasticclaw/elasticclaw/pkg/types/convert"
	"gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"
	"nhooyr.io/websocket"
)

// Phase B2 tests (04-test-plan §3): the claws stage-model columns, the
// stage_models value written at creation, its accessor, and the exact-id
// OpenAI seeding that replaced Stage A's openai/* wildcard. Fixture keys are
// fake.

// stageModelColumns are the five claws columns Phase B2 adds, with the shape
// each must have on fresh and migrated databases.
var stageModelColumns = []struct {
	name, typ string
	notNull   int
	dflt      sql.NullString
}{
	{"stage_models", "TEXT", 0, sql.NullString{}},
	{"desired_model", "TEXT", 1, sql.NullString{String: "''", Valid: true}},
	{"desired_model_generation", "INTEGER", 1, sql.NullString{String: "0", Valid: true}},
	{"applied_model", "TEXT", 1, sql.NullString{String: "''", Valid: true}},
	{"model_fallback", "TEXT", 1, sql.NullString{String: "''", Valid: true}},
}

func assertStageModelColumnShapes(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, want := range stageModelColumns {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('claws') WHERE name=?`, want.name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("claws.%s columns = %d, want 1", want.name, n)
		}
		var typ string
		var notNull int
		var dflt sql.NullString
		if err := db.QueryRow(`SELECT type, "notnull", dflt_value FROM pragma_table_info('claws') WHERE name=?`, want.name).Scan(&typ, &notNull, &dflt); err != nil {
			t.Fatal(err)
		}
		if typ != want.typ || notNull != want.notNull || dflt != want.dflt {
			t.Errorf("claws.%s type=%q notnull=%d default=%+v, want %q %d %+v", want.name, typ, notNull, dflt, want.typ, want.notNull, want.dflt)
		}
	}
}

// stageModelRow is the B2 state of one claw row.
type stageModelRow struct {
	StageModels   sql.NullString
	DesiredModel  string
	DesiredGen    int64
	AppliedModel  string
	ModelFallback string
}

func readStageModelRow(t *testing.T, db *sql.DB, clawID string) stageModelRow {
	t.Helper()
	var r stageModelRow
	if err := db.QueryRow(`SELECT stage_models, desired_model, desired_model_generation, applied_model, model_fallback FROM claws WHERE id=?`, clawID).
		Scan(&r.StageModels, &r.DesiredModel, &r.DesiredGen, &r.AppliedModel, &r.ModelFallback); err != nil {
		t.Fatalf("read stage model columns of %s: %v", clawID, err)
	}
	return r
}

// T-B2.1: a Stage A database (claws with llm_providers, rows present) gains
// the five columns; existing rows read NULL / defaults (no backfill) and keep
// their data; a second migration neither fails nor resets values written
// after the first one.
func TestMigrateAddsStageModelColumns(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "hub.db")+"?_time_format=sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE claws (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		name TEXT NOT NULL,
		template TEXT NOT NULL DEFAULT '',
		provider TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'offline',
		created_at DATETIME NOT NULL,
		llm_providers TEXT
	)`); err != nil {
		t.Fatalf("create pre-B claws table: %v", err)
	}
	for _, id := range []string{"old-1", "old-2"} {
		if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,provider,status,created_at,llm_providers) VALUES(?,?,?,?,?,?,?)`,
			id, "tenant", "Claw "+id, "docker", "connected", time.Now(), `["anthropic","openai"]`); err != nil {
			t.Fatal(err)
		}
	}

	if err := migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	assertStageModelColumnShapes(t, db)
	for _, id := range []string{"old-1", "old-2"} {
		if got := readStageModelRow(t, db, id); got != (stageModelRow{}) {
			t.Errorf("claw %s after migration = %+v, want NULL stage_models and zero defaults", id, got)
		}
		var name, providers string
		if err := db.QueryRow(`SELECT name, llm_providers FROM claws WHERE id=?`, id).Scan(&name, &providers); err != nil {
			t.Fatal(err)
		}
		if name != "Claw "+id || providers != `["anthropic","openai"]` {
			t.Errorf("claw %s lost data: name=%q llm_providers=%q", id, name, providers)
		}
	}

	// Values written by later phases survive a rerun (hub restart).
	if _, err := db.Exec(`UPDATE claws SET stage_models=?, desired_model='openai/gpt-5.5', desired_model_generation=7, applied_model='openai/gpt-5.5', model_fallback='{"reason":"x"}' WHERE id='old-1'`,
		`["openai/gpt-5.5"]`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(db); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	assertStageModelColumnShapes(t, db)
	want := stageModelRow{StageModels: sql.NullString{String: `["openai/gpt-5.5"]`, Valid: true}, DesiredModel: "openai/gpt-5.5", DesiredGen: 7, AppliedModel: "openai/gpt-5.5", ModelFallback: `{"reason":"x"}`}
	if got := readStageModelRow(t, db, "old-1"); got != want {
		t.Fatalf("old-1 after rerun = %+v, want %+v", got, want)
	}
	if got := readStageModelRow(t, db, "old-2"); got != (stageModelRow{}) {
		t.Fatalf("old-2 after rerun = %+v, want NULL and zero defaults", got)
	}
}

// T-B2.2: a fresh schema has the same five columns and defaults; a claw the
// bridge registration upsert creates reads stage_models NULL (feature off),
// and re-registering a created claw never rewrites its stored ids.
func TestFreshSchemaHasStageModelColumns(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	assertStageModelColumnShapes(t, db)
	if _, err := db.Exec(`INSERT INTO tenants(id,name,token,claw_token,created_at) VALUES('tenant','Tenant','token','claw-token',?)`, now()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,provider,status,created_at) VALUES('fresh','tenant','Fresh','noop','connected',?)`, now()); err != nil {
		t.Fatal(err)
	}
	if got := readStageModelRow(t, db, "fresh"); got != (stageModelRow{}) {
		t.Fatalf("claw inserted without the columns = %+v, want NULL stage_models and zero defaults", got)
	}

	t.Run("bridge register upsert", func(t *testing.T) {
		s, db := NewTestServerWithConfig(t, &types.HubConfig{ClawToken: "claw-token"}, "", "", "")
		const stored = `["openai/gpt-5.5"]`
		if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,status,created_at,stage_models) VALUES('created-claw','test-tenant-id','created-claw','starting',?,?)`, now(), stored); err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(s.Handler())
		t.Cleanup(ts.Close)
		for _, id := range []string{"bridge-only-claw", "created-claw"} {
			conn := connectTestClaw(t, s, ts, id)
			t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })
		}
		if got := readStageModelRow(t, db, "bridge-only-claw").StageModels; got.Valid {
			t.Fatalf("upsert-created claw stage_models = %q, want NULL", got.String)
		}
		if got := readStageModelRow(t, db, "created-claw").StageModels; !got.Valid || got.String != stored {
			t.Fatalf("re-registered claw stage_models = %+v, want %q untouched", got, stored)
		}
	})
}

// T-B2.3: next to the unchanged provider set, creation returns the exact
// stage ids: distinct, sorted, trimmed, present non-terminal stages that pass
// ParseStageModel; "[]" (never NULL) when there are none.
func TestClawLLMProvidersForCreateReturnsStageModelIDs(t *testing.T) {
	anthropicAndOpenAI := &types.HubConfig{LLMKeys: types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}}
	for _, tc := range []struct {
		name          string
		cfg           *types.HubConfig
		defaultModel  string
		stages        []types.StageModelRef
		wantProviders string
		wantIDs       string
	}{
		{name: "no stage models", cfg: anthropicAndOpenAI, wantProviders: `["anthropic"]`, wantIDs: `[]`},
		{name: "nil hub config", cfg: nil, wantProviders: "", wantIDs: `[]`},
		{name: "default model is not a stage id", cfg: anthropicAndOpenAI, defaultModel: "openai/gpt-5.5", wantProviders: `["openai"]`, wantIDs: `[]`},
		{name: "distinct and sorted", cfg: anthropicAndOpenAI,
			stages: []types.StageModelRef{
				stageModel("implement", "openai/gpt-5.5"),
				stageModel("review", "anthropic/claude-haiku-4-5"),
				stageModel("plan", "openai/gpt-5.5"),
				stageModel("polish", "openai/gpt-5.4-mini"),
			},
			wantProviders: `["anthropic","openai"]`,
			wantIDs:       `["anthropic/claude-haiku-4-5","openai/gpt-5.4-mini","openai/gpt-5.5"]`},
		{name: "padded ids stored trimmed and collapsed", cfg: anthropicAndOpenAI,
			stages: []types.StageModelRef{
				stageModel("plan", " openai/gpt-5.5\t"),
				stageModel("implement", "openai/gpt-5.5"),
			},
			wantProviders: `["anthropic","openai"]`,
			wantIDs:       `["openai/gpt-5.5"]`},
		{name: "terminal, absent and invalid models skipped", cfg: anthropicAndOpenAI,
			stages: []types.StageModelRef{
				{StageID: "verify"},
				{StageID: "done", Model: "openai/gpt-5.4", Present: true, Terminal: true},
				stageModel("a", "openai/a b"),
				stageModel("b", "codex/gpt-5.5"),
				stageModel("c", "OpenAI/gpt-5.5"),
				stageModel("d", ""),
				stageModel("e", "openai/gpt$(touch pwned)"),
				stageModel("f", "openai/"+strings.Repeat("x", 129)),
				stageModel("g", "anthropic/claude-haiku-4-5"),
			},
			wantProviders: `["anthropic"]`,
			wantIDs:       `["anthropic/claude-haiku-4-5"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers, ids, _ := llmProvidersForCreate(tc.cfg, tc.defaultModel, "", tc.stages)
			if providers != tc.wantProviders {
				t.Errorf("llm_providers = %q, want %q", providers, tc.wantProviders)
			}
			if ids != tc.wantIDs {
				t.Errorf("stage_models = %q, want %q", ids, tc.wantIDs)
			}
		})
	}

	// Every workflow representation yields the same ids; the judge model
	// inside on_enter is not a stage model.
	var fromStages types.WorkflowConfig
	if err := yaml.Unmarshal([]byte(llmProvStageModelsV1), &fromStages); err != nil {
		t.Fatalf("parse v1 workflow: %v", err)
	}
	converted, err := convert.Convert(convert.KindWorkflow, []byte(llmProvStageModelsV1), convert.Options{To: "2"})
	if err != nil {
		t.Fatalf("convert v1 -> v2: %v", err)
	}
	for _, tc := range []struct {
		name string
		wf   *types.WorkflowConfig
	}{
		{"v1 stages", &fromStages},
		{"v1 pipeline yaml only", &types.WorkflowConfig{Name: "stage-models", PipelineYAML: llmProvStageModelsPipelineYAML}},
		{"v2 raw config", &types.WorkflowConfig{Name: "stage-models", RawConfig: llmProvStageModelsV2}},
		{"v1 converted to v2", &types.WorkflowConfig{Name: "stage-models", RawConfig: string(converted.Output)}},
	} {
		t.Run("source/"+tc.name, func(t *testing.T) {
			providers, ids, _ := llmProvidersForCreate(anthropicAndOpenAI, "", "", workflowStageModels(tc.wf))
			if providers != `["anthropic","openai"]` || ids != `["anthropic/claude-sonnet-4-6","openai/gpt-5.5"]` {
				t.Fatalf("got providers %q ids %q, want [anthropic openai] and [anthropic/claude-sonnet-4-6 openai/gpt-5.5]", providers, ids)
			}
		})
	}

	s := &Server{hubCfg: anthropicAndOpenAI}
	if _, ids, _ := s.clawLLMProvidersForCreate("", "", nil); ids != `[]` {
		t.Fatalf("clawLLMProvidersForCreate without stage models = %q, want []", ids)
	}
}

// T-B2.13: the accessor re-validates a column written directly: NULL,
// missing rows, invalid JSON and JSON null are nil (feature off; the invalid
// value is never logged); "[]" is a non-nil empty slice (feature on); padded,
// forged and non-string entries are dropped, valid ids kept in order.
func TestLoadClawStageModelsRawDropsForgedIDs(t *testing.T) {
	s, db := newReaperTestServer(t, &types.HubConfig{})
	insert := func(id string, stageModels any) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,provider,status,created_at,stage_models) VALUES(?,'tenant',?,'noop','connected',?,?)`,
			id, id, now(), stageModels); err != nil {
			t.Fatal(err)
		}
	}
	forged, _ := json.Marshal([]any{
		"openai/gpt-5.5",
		"openai/gpt$(touch /tmp/pwn)",
		"openai/a'b",
		`openai/a"b`,
		"openai/gpt-5.5\nrm -rf /",
		" openai/gpt-5.4-mini",
		"openai/gpt-5.4-mini ",
		"openai/" + strings.Repeat("x", 129),
		"openai/" + strings.Repeat("y", 128),
		"codex/gpt-5.5",
		"unknown-provider/x",
		"",
		7, nil, map[string]any{"id": "openai/gpt-5.5"}, []any{"openai/gpt-5.5"},
		"anthropic/claude-haiku-4-5",
	})
	insert("null-claw", nil)
	insert("invalid-json", `["openai/gpt-5.5" SECRET-INVALID`)
	insert("json-null", `null`)
	insert("json-object", `{"SECRET-OBJECT":1}`)
	insert("empty-array", `[]`)
	insert("forged", string(forged))

	logs := captureLLMProviderLogs(t)
	for _, tc := range []struct {
		id   string
		want []string
	}{
		{"null-claw", nil},
		{"missing-claw", nil},
		{"invalid-json", nil},
		{"json-null", nil},
		{"json-object", nil},
		{"empty-array", []string{}},
		{"forged", []string{"openai/gpt-5.5", "openai/" + strings.Repeat("y", 128), "anthropic/claude-haiku-4-5"}},
	} {
		got := loadClawStageModelsRaw(s.db, tc.id)
		if (got == nil) != (tc.want == nil) || !slices.Equal(got, tc.want) {
			t.Errorf("loadClawStageModelsRaw(%s) = %#v, want %#v", tc.id, got, tc.want)
		}
	}
	out := logs.String()
	if !strings.Contains(out, "ignoring invalid stage_models value") {
		t.Fatalf("invalid JSON was not logged: %q", out)
	}
	for _, leaked := range []string{"SECRET-INVALID", "SECRET-OBJECT", "gpt-5.5", "pwn"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("log carries the stored value (%q): %q", leaked, out)
		}
	}
}

// T-B2.5: the openai/ ids to seed. The default model is left out only when
// the active key is openai, whose base builder already writes its entry.
func TestOpenAIStageModelsToSeed(t *testing.T) {
	for _, tc := range []struct {
		name         string
		providers    []string
		active       string
		extras       []string
		stageModels  []string
		defaultModel string
		want         []string
	}{
		{"anthropic active, openai extra", []string{"anthropic", "openai"}, "anthropic", []string{"openai"},
			[]string{"openai/gpt-5.5", "anthropic/claude-haiku-4-5"}, "anthropic/claude-sonnet-4-6", []string{"openai/gpt-5.5"}},
		{"single-provider openai excludes its default", []string{"openai"}, "openai", nil,
			[]string{"openai/gpt-5.4-mini", "openai/gpt-5.5"}, "openai/gpt-5.5", []string{"openai/gpt-5.4-mini"}},
		{"openai extra keeps an openai default", []string{"openai", "anthropic"}, "anthropic", []string{"openai"},
			[]string{"anthropic/claude-haiku-4-5", "openai/gpt-5.5"}, "openai/gpt-5.5", []string{"openai/gpt-5.5"}},
		{"openai in set but not registrable", []string{"anthropic", "openai"}, "anthropic", nil,
			[]string{"openai/gpt-5.5"}, "", nil},
		{"openai not in set", []string{"anthropic"}, "anthropic", nil,
			[]string{"openai/gpt-5.5"}, "", nil},
		{"codex active never seeds", []string{"codex", "openai", "anthropic"}, "codex", []string{"anthropic"},
			[]string{"openai/gpt-5.4-mini"}, "openai/gpt-5.5", nil},
		{"anthropic ids never returned", []string{"openai", "anthropic"}, "openai", []string{"anthropic"},
			[]string{"anthropic/claude-haiku-4-5", "anthropic/claude-sonnet-4-6"}, "openai/gpt-5.5", nil},
		{"nil stage models", []string{"anthropic", "openai"}, "anthropic", []string{"openai"}, nil, "", nil},
		{"forged duplicates seeded once", []string{"openai"}, "openai", nil,
			[]string{"openai/gpt-5.4-mini", "openai/gpt-5.4-mini"}, "openai/gpt-5.5", []string{"openai/gpt-5.4-mini"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := openAIStageModelsToSeed(tc.providers, tc.active, tc.extras, tc.stageModels, tc.defaultModel)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("openAIStageModelsToSeed = %q, want %q", got, tc.want)
			}
		})
	}
	if got := buildOpenClawExtraProviderConfig([]string{}); got != "" {
		t.Fatalf("empty id list snippet = %q, want empty", got)
	}
}

var seedPayloadAssignment = regexp.MustCompile(`ELASTICCLAW_SEED_MODELS_B64='([^']*)'`)

// seedPayload returns the ids the seed snippet in shell carries, or nil when
// shell has no seed snippet. It fails when the quoted payload is not pure
// base64 or does not decode to a JSON string array.
func seedPayload(t *testing.T, shell string) []string {
	t.Helper()
	matches := seedPayloadAssignment.FindAllStringSubmatch(shell, -1)
	if len(matches) == 0 {
		return nil
	}
	if len(matches) > 1 {
		t.Fatalf("shell carries %d seed snippets, want one", len(matches))
	}
	encoded := matches[0][1]
	if !regexp.MustCompile(`^[A-Za-z0-9+/]+=*$`).MatchString(encoded) {
		t.Fatalf("seed payload %q is not pure base64", encoded)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode seed payload: %v", err)
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatalf("seed payload %s is not a string array: %v", raw, err)
	}
	return ids
}

// runSeedSnippet runs a seed snippet with bash against a temp HOME holding
// initial (nil = no file) and returns agents.defaults.models, the file bytes,
// the HOME and the combined output.
func runSeedSnippet(t *testing.T, snippet string, initial map[string]any) (models map[string]any, data []byte, home, output string) {
	t.Helper()
	home = t.TempDir()
	if initial != nil {
		writeOpenClawConfig(t, home, initial)
	}
	cmd := exec.Command("bash", "-c", snippet)
	cmd.Env = envWithout([]string{"HOME"}, "HOME="+home)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run seed snippet: %v\n%s", err, out)
	}
	data, err = os.ReadFile(filepath.Join(home, ".openclaw", "openclaw.json"))
	if err != nil {
		t.Fatalf("read openclaw.json: %v", err)
	}
	models, _ = agentDefaultsOf(t, data)["models"].(map[string]any)
	return models, data, home, string(out)
}

// T-B2.7: ids reach the shell only as base64 data, and Python re-validates
// each one against the A-D1 pattern, so a forged list that bypassed Go
// validation never executes, never reaches openclaw.json and is never echoed,
// while its valid ids are still written.
func TestBuildOpenClawExtraProviderConfigPassesIDsAsData(t *testing.T) {
	longValid := "openai/" + strings.Repeat("b", 128)
	forged := []string{
		"openai/gpt-5.4-mini",
		"openai/gpt$(touch $HOME/pwn)",
		"openai/a'b",
		"openai/gpt-5.5\nopenai/injected",
		"openai/" + strings.Repeat("a", 129),
		" openai/gpt-5.5",
		longValid,
	}
	snippet := buildOpenClawExtraProviderConfig(forged)
	if !strings.HasPrefix(snippet, "ELASTICCLAW_SEED_MODELS_B64='") {
		t.Fatalf("snippet does not start with the payload assignment:\n%s", snippet)
	}
	if got := seedPayload(t, snippet); !slices.Equal(got, forged) {
		t.Fatalf("payload = %q, want the ids as given", got)
	}
	shellText := seedPayloadAssignment.ReplaceAllString(snippet, "")
	for _, leaked := range []string{"gpt", "pwn", "a'b", "injected", "aaaa", "bbbb"} {
		assertNotContains(t, shellText, leaked, "no id text outside the base64 payload")
	}
	requireBashAndPython(t)

	t.Run("forged ids dropped, valid ids written", func(t *testing.T) {
		models, _, home, out := runSeedSnippet(t, snippet, nil)
		want := map[string]any{"openai/gpt-5.4-mini": openClawRuntimeEntry, longValid: openClawRuntimeEntry}
		if !reflect.DeepEqual(models, want) {
			t.Fatalf("models = %#v, want %#v", models, want)
		}
		if _, err := os.Stat(filepath.Join(home, "pwn")); !os.IsNotExist(err) {
			t.Fatalf("a forged id was executed: $HOME/pwn exists (stat err %v)", err)
		}
		if strings.TrimSpace(out) != "OpenClaw extra providers registered: openai" {
			t.Fatalf("output = %q, want only the provider line (no id echoed)", out)
		}
	})
	t.Run("non-string entries dropped", func(t *testing.T) {
		raw, _ := json.Marshal([]any{"openai/gpt-5.4-mini", 5, nil, map[string]any{"id": "openai/gpt-5.5"}, []any{"openai/gpt-5.5"}, "anthropic/claude-haiku-4-5"})
		crafted := seedPayloadAssignment.ReplaceAllLiteralString(snippet, "ELASTICCLAW_SEED_MODELS_B64='"+base64.StdEncoding.EncodeToString(raw)+"'")
		models, _, _, _ := runSeedSnippet(t, crafted, nil)
		want := map[string]any{"openai/gpt-5.4-mini": openClawRuntimeEntry}
		if !reflect.DeepEqual(models, want) {
			t.Fatalf("models = %#v, want %#v", models, want)
		}
	})
}

// T-B2.8: without stage ids (NULL column = nil, or "[]" = empty) and with
// Anthropic-only ids, single-provider bundles equal today's builders and
// multi-provider bundles equal Stage A's minus its wildcard snippet: the same
// extra auth blocks, no seed snippet, no openai/* write.
func TestOpenClawLLMBootstrapWithoutStageModelsUnchanged(t *testing.T) {
	noOpenAIIDs := [][]string{nil, {}, {"anthropic/claude-haiku-4-5"}}
	t.Run("single provider", func(t *testing.T) {
		for _, fx := range bootstrapGoldenFixtures() {
			today := todayOpenClawLLMBootstrap(fx.keys, fx.keyName, fx.defaultModel)
			for _, providers := range fx.providers {
				for _, ids := range noOpenAIIDs {
					if got := buildOpenClawLLMBootstrap(fx.keys, fx.keyName, fx.defaultModel, providers, ids); got != today {
						t.Errorf("%s with providers %q and stage ids %#v: bundle differs from today's builders", fx.name, providers, ids)
					}
				}
			}
		}
	})
	t.Run("multi provider", func(t *testing.T) {
		keys := multiProviderKeys()
		for _, tc := range []struct {
			keyName, defaultModel string
			providers             []string
			extra                 string
		}{
			{"anthropic-main", "anthropic/claude-sonnet-4-6", []string{"anthropic", "openai"}, "openai"},
			{"openai-main", "openai/gpt-5.5", []string{"openai", "anthropic"}, "anthropic"},
		} {
			today := todayOpenClawLLMBootstrap(keys, tc.keyName, tc.defaultModel)
			extraAuth := buildOpenClawExtraAPIKeyAuthSyncShell(keys, tc.keyName, []string{tc.extra})
			for _, ids := range noOpenAIIDs {
				b := buildOpenClawLLMBootstrap(keys, tc.keyName, tc.defaultModel, tc.providers, ids)
				if b.ProviderConfig != today.ProviderConfig {
					t.Errorf("%s with stage ids %#v: ProviderConfig is not today's snippet alone:\n%s", tc.keyName, ids, b.ProviderConfig)
				}
				if b.APIKeyAuthSync != joinShell(extraAuth, today.APIKeyAuthSync) || b.RestoreReapply != extraAuth {
					t.Errorf("%s with stage ids %#v: extra auth blocks changed", tc.keyName, ids)
				}
				for _, field := range []string{b.ProviderConfig, b.RestoreReapply} {
					assertNotContains(t, field, "ELASTICCLAW_SEED_MODELS_B64", "a seed snippet")
					assertNotContains(t, field, "openai/*", "a Stage A wildcard")
				}
			}
		}
	})
}

// T-B2.14 (R10): when the default model is openai/ but the active key is not
// openai (a mismatched default, OpenAI reached as an extra), the base builder
// writes no OpenAI runtime entry, so the default id is seeded and ends up on
// the OpenClaw runtime. With an openai active key the base builder writes it
// itself, which is why the seed leaves it out.
func TestSeedIncludesDefaultModelOnKeyMismatch(t *testing.T) {
	keys := multiProviderKeys()
	stages := []types.StageModelRef{stageModel("plan", "anthropic/claude-haiku-4-5"), stageModel("implement", "openai/gpt-5.5")}

	t.Run("anthropic key with openai default", func(t *testing.T) {
		// Creation derives the stored columns exactly as for a real claw.
		providersJSON, idsJSON, _ := llmProvidersForCreate(&types.HubConfig{LLMKeys: keys}, "openai/gpt-5.5", "anthropic-main", stages)
		var providers, ids []string
		if err := json.Unmarshal([]byte(providersJSON), &providers); err != nil {
			t.Fatalf("llm_providers %q: %v", providersJSON, err)
		}
		if err := json.Unmarshal([]byte(idsJSON), &ids); err != nil {
			t.Fatalf("stage_models %q: %v", idsJSON, err)
		}
		b := buildOpenClawLLMBootstrap(keys, "anthropic-main", "openai/gpt-5.5", providers, ids)
		if got := seedPayload(t, b.ProviderConfig); !slices.Equal(got, []string{"openai/gpt-5.5"}) {
			t.Fatalf("seeded ids = %q, want [openai/gpt-5.5] (providers %q)", got, providers)
		}
		requireBashAndPython(t)
		home := t.TempDir()
		models, _ := agentDefaultsOf(t, runOpenClawConfig(t, b.ProviderConfig, home, "OPENCLAW_DEFAULT_MODEL=openai/gpt-5.5"))["models"].(map[string]any)
		if !reflect.DeepEqual(models["openai/gpt-5.5"], openClawRuntimeEntry) {
			t.Fatalf(`models["openai/gpt-5.5"] = %#v, want the OpenClaw runtime entry (models %#v)`, models["openai/gpt-5.5"], models)
		}
	})
	t.Run("openai key writes its default entry itself", func(t *testing.T) {
		openAIOnly := types.LLMKeysList{{Name: "openai-main", Provider: "openai", APIKey: "sk-test-openai", Default: true}}
		b := buildOpenClawLLMBootstrap(openAIOnly, "openai-main", "openai/gpt-5.5", []string{"openai"}, []string{"openai/gpt-5.4-mini", "openai/gpt-5.5"})
		if got := seedPayload(t, b.ProviderConfig); !slices.Equal(got, []string{"openai/gpt-5.4-mini"}) {
			t.Fatalf("seeded ids = %q, want [openai/gpt-5.4-mini]", got)
		}
		requireBashAndPython(t)
		models, _ := agentDefaultsOf(t, runOpenClawConfig(t, b.ProviderConfig, t.TempDir(), "OPENCLAW_DEFAULT_MODEL=openai/gpt-5.5"))["models"].(map[string]any)
		want := map[string]any{"openai/gpt-5.4-mini": openClawRuntimeEntry, "openai/gpt-5.5": openClawRuntimeEntry}
		if !reflect.DeepEqual(models, want) {
			t.Fatalf("models = %#v, want %#v", models, want)
		}
	})
}

// T-B2.11: docker bootstrap seeds exactly the stored OpenAI ids; a NULL row
// keeps the Stage A extras without any seed or wildcard.
func TestProvisionDockerPassesStageModels(t *testing.T) {
	keys := types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}
	fields := []string{"ELASTICCLAW_PROVIDER_CONFIG", "ELASTICCLAW_API_KEY_AUTH_SYNC", "ELASTICCLAW_OAUTH_AUTH_SYNC", "ELASTICCLAW_ONBOARD_FLAGS"}

	t.Run("stored ids", func(t *testing.T) {
		s, db := newDockerLLMProvidersServer(t, keys, `["anthropic","openai"]`)
		if _, err := db.Exec(`UPDATE claws SET stage_models=? WHERE id='retry-claw'`, `["anthropic/claude-haiku-4-5","openai/gpt-5.5"]`); err != nil {
			t.Fatal(err)
		}
		env := provisionDockerEnv(t, s)
		providerConfig := env["ELASTICCLAW_PROVIDER_CONFIG"]
		if got := seedPayload(t, providerConfig); !slices.Equal(got, []string{"openai/gpt-5.5"}) {
			t.Fatalf("seeded ids = %q, want [openai/gpt-5.5]", got)
		}
		assertNotContains(t, providerConfig, "'openai/*'] =", "a Stage A wildcard write")
		if !strings.HasSuffix(providerConfig, "\n"+buildOpenClawProviderConfig(keys, "")) {
			t.Fatal("today's provider config must stay last")
		}
		if !strings.Contains(env["ELASTICCLAW_API_KEY_AUTH_SYNC"], "--profile-id openai:default") {
			t.Fatal("the openai extra auth block is missing")
		}
		assertNoKeyValues(t, env, keys, fields...)
	})
	t.Run("null row", func(t *testing.T) {
		s, _ := newDockerLLMProvidersServer(t, keys, `["anthropic","openai"]`)
		env := provisionDockerEnv(t, s)
		want := buildOpenClawLLMBootstrap(keys, "", env["OPENCLAW_DEFAULT_MODEL"], []string{"anthropic", "openai"}, nil)
		if env["ELASTICCLAW_PROVIDER_CONFIG"] != buildOpenClawProviderConfig(keys, "") || env["ELASTICCLAW_PROVIDER_CONFIG"] != want.ProviderConfig {
			t.Fatalf("ELASTICCLAW_PROVIDER_CONFIG is not today's provider config alone:\n%s", env["ELASTICCLAW_PROVIDER_CONFIG"])
		}
		if env["ELASTICCLAW_API_KEY_AUTH_SYNC"] != want.APIKeyAuthSync || !strings.Contains(want.APIKeyAuthSync, "--profile-id openai:default") {
			t.Fatal("ELASTICCLAW_API_KEY_AUTH_SYNC lost the Stage A openai extra")
		}
		assertNoKeyValues(t, env, keys, fields...)
	})
}

// T-B2.12 (B2.9 guard): the re-provision paths (checkpoint restore / retry
// and the pending-queue promotion) re-read the stored ids for the bootstrap
// bundle and never rewrite the column, even when the stored value is not what
// creation would compute today.
func TestProvisionStoredClawReadsStageModels(t *testing.T) {
	// Unsorted and spaced: a recompute (sorted, json.Marshal) would differ.
	const stored = `["openai/gpt-5.5", "anthropic/claude-haiku-4-5", "openai/gpt-5.4-mini"]`
	keys := types.LLMKeysList{llmProvAnthropicKey(true), llmProvOpenAIKey("openai-team-alias", false)}
	for _, tc := range []struct {
		name      string
		provision func(s *Server)
	}{
		{"provisionStoredClaw", func(s *Server) { s.provisionStoredClaw("retry-claw") }},
		{"provisionPendingClaw", func(s *Server) { s.provisionPendingClaw("retry-claw") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db := newDockerLLMProvidersServer(t, keys, `["anthropic","openai"]`)
			s.hubCfg.Providers = map[string]types.ProviderConfig{"docker": {}}
			if _, err := db.Exec(`UPDATE claws SET provider='docker', template_files='{}', stage_models=? WHERE id='retry-claw'`, stored); err != nil {
				t.Fatal(err)
			}
			env := captureDockerEnv(t)
			tc.provision(s)
			got := env()
			if got == nil {
				t.Fatal("the claw did not reach Docker container creation")
			}
			if ids := seedPayload(t, got["ELASTICCLAW_PROVIDER_CONFIG"]); !slices.Equal(ids, []string{"openai/gpt-5.5", "openai/gpt-5.4-mini"}) {
				t.Fatalf("seeded ids = %q, want the stored openai ids in stored order", ids)
			}
			if column := readStageModelRow(t, db, "retry-claw").StageModels; !column.Valid || column.String != stored {
				t.Fatalf("stage_models = %+v, want %q untouched", column, stored)
			}
		})
	}
}
