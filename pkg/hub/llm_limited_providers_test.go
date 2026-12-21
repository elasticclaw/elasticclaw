package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	"nhooyr.io/websocket"
)

// Fake keys only: none of these is a real credential.
const (
	lpAnthropicKey    = "lp-anthropic-main"
	lpOpenAIKey       = "lp-openai-main"
	lpAnthropicSecret = "sk-ant-lp-fake-0000"
	lpOpenAISecret    = "sk-openai-lp-fake-0000"
	lpProviderMessage = "lp-provider-sentence: You have reached your specified API usage limits."
)

func lpKeys() types.LLMKeysList {
	return types.LLMKeysList{
		{Name: lpAnthropicKey, Provider: "anthropic", APIKey: lpAnthropicSecret, Default: true},
		{Name: lpOpenAIKey, Provider: "openai", APIKey: lpOpenAISecret},
	}
}

func lpServer(t *testing.T, auth *types.AuthConfig) *Server {
	t.Helper()
	s, _ := NewTestServerWithConfig(t, &types.HubConfig{ClawToken: "claw-token", LLMKeys: lpKeys(), Auth: auth}, "", "", "")
	return s
}

// lpInsertClaw stores a claw row; providersJSON "" stores NULL (a claw created
// before llm_providers existed).
func lpInsertClaw(t *testing.T, s *Server, id, llmKey, providersJSON, defaultModel, tags string) {
	t.Helper()
	var providers any
	if providersJSON != "" {
		providers = providersJSON
	}
	if tags == "" {
		tags = "[]"
	}
	if _, err := s.db.Exec(
		`INSERT INTO claws(id, tenant_id, name, status, llm_key, llm_providers, default_model, tags, created_at) VALUES(?,?,?,?,?,?,?,?,datetime('now'))`,
		id, "test-tenant-id", id, "offline", llmKey, providers, defaultModel, tags); err != nil {
		t.Fatalf("insert claw %s: %v", id, err)
	}
}

// lpServe runs one API request against the handler that owns the path. A
// handler that runs a query while its own cursor holds the test server's only
// DB connection never returns, so a hang is reported as that deadlock.
func lpServe(t *testing.T, s *Server, method, path, login string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	ctx := context.WithValue(req.Context(), ctxTenantKey{}, "test-tenant-id")
	if login != "" {
		ctx = context.WithValue(ctx, ctxGitHubLoginKey{}, login)
	}
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		rest := strings.TrimPrefix(path, "/api/claws/")
		switch {
		case path == "/api/claws":
			s.handleClaws(rec, req)
		case !strings.Contains(rest, "/"):
			req.SetPathValue("id", rest)
			s.handleClawDetail(rec, req)
		default:
			s.handleClawSubresource(rec, req)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s %s did not return: a query waited on the single DB connection", method, path)
	}
	return rec
}

func lpDecode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return out
}

func lpListByID(t *testing.T, s *Server, login string) map[string]types.Claw {
	t.Helper()
	rec := lpServe(t, s, http.MethodGet, "/api/claws", login)
	lpAssertSafePayload(t, rec.Body.Bytes())
	out := map[string]types.Claw{}
	for _, c := range lpDecode[[]types.Claw](t, rec) {
		out[c.ID] = c
	}
	return out
}

func lpDetail(t *testing.T, s *Server, clawID string) types.Claw {
	t.Helper()
	rec := lpServe(t, s, http.MethodGet, "/api/claws/"+clawID, "")
	lpAssertSafePayload(t, rec.Body.Bytes())
	return lpDecode[types.Claw](t, rec)
}

func lpLimitEndpoint(t *testing.T, s *Server, clawID string) map[string]any {
	t.Helper()
	rec := lpServe(t, s, http.MethodGet, "/api/claws/"+clawID+"/llm-limit", "")
	lpAssertSafeEntries(t, rec.Body.Bytes())
	return lpDecode[map[string]any](t, rec)
}

// lpAssertSafePayload fails when a claw payload carries a key name, a key
// secret or the provider's sentence anywhere, or a limited_providers entry
// with any field beyond the four public ones.
func lpAssertSafePayload(t *testing.T, body []byte) {
	t.Helper()
	for _, secret := range []string{lpAnthropicKey, lpOpenAIKey, lpAnthropicSecret, lpOpenAISecret, "lp-provider-sentence", "key_id", "detected"} {
		if strings.Contains(string(body), secret) {
			t.Errorf("claw payload leaks %q: %s", secret, body)
		}
	}
	lpAssertSafeEntries(t, body)
}

func lpAssertSafeEntries(t *testing.T, body []byte) {
	t.Helper()
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	allowed := map[string]bool{"provider": true, "retry_at": true, "reason": true, "active": true}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			for k, child := range v {
				if k != "limited_providers" {
					walk(child)
					continue
				}
				entries, ok := child.([]any)
				if !ok || len(entries) == 0 {
					t.Errorf("limited_providers = %#v, want a non-empty array or no field", child)
					continue
				}
				for _, entry := range entries {
					fields, _ := entry.(map[string]any)
					for field := range fields {
						if !allowed[field] {
							t.Errorf("limited_providers entry exposes %q: %v", field, fields)
						}
					}
					if _, ok := fields["provider"].(string); !ok {
						t.Errorf("limited_providers entry without provider: %v", fields)
					}
					if _, ok := fields["active"].(bool); !ok {
						t.Errorf("limited_providers entry without active: %v", fields)
					}
					if reason, ok := fields["reason"]; ok && reason != types.LLMLimitUsage && reason != types.LLMLimitCredit {
						t.Errorf("limited_providers reason %v is not a public reason code", reason)
					}
				}
			}
		}
	}
	walk(doc)
}

func lpLiveConn(t *testing.T, s *Server, clawID string) *clawConn {
	t.Helper()
	s.mu.RLock()
	cc := s.claws[clawID]
	s.mu.RUnlock()
	if cc == nil {
		t.Fatalf("claw %s is not connected", clawID)
	}
	return cc
}

func lpGateBlocked(cc *clawConn) bool {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	return cc.deliveryBlockedLocked()
}

func lpEntry(provider string, retryAt time.Time, reason string, active bool) types.ClawLimitedProvider {
	entry := types.ClawLimitedProvider{Provider: provider, Reason: reason, Active: active}
	if !retryAt.IsZero() {
		at := retryAt.UTC()
		entry.RetryAt = &at
	}
	return entry
}

func lpAssertEntries(t *testing.T, label string, got, want []types.ClawLimitedProvider) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: limited_providers = %s, want %s", label, lpJSON(got), lpJSON(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		sameRetry := (g.RetryAt == nil) == (w.RetryAt == nil) && (g.RetryAt == nil || g.RetryAt.Equal(*w.RetryAt))
		if g.Provider != w.Provider || g.Reason != w.Reason || g.Active != w.Active || !sameRetry {
			t.Fatalf("%s: limited_providers = %s, want %s", label, lpJSON(got), lpJSON(want))
		}
	}
}

func lpJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func lpLatch(s *Server, clawID, reason string, regainAt time.Time) {
	s.handleLLMUsageLimit(nil, clawID, types.LLMUsageLimit{Reason: reason, RegainAt: regainAt, Message: lpProviderMessage})
}

func lpRegainAt(d time.Duration) time.Time {
	return time.Now().UTC().Add(d).Truncate(time.Second)
}

func TestLLMLimitKeyIdentity(t *testing.T) {
	withDefault := &types.HubConfig{LLMKeys: lpKeys()}
	noDefault := &types.HubConfig{LLMKeys: types.LLMKeysList{
		{Name: lpAnthropicKey, Provider: "anthropic", APIKey: lpAnthropicSecret},
		{Name: lpOpenAIKey, Provider: "openai", APIKey: lpOpenAISecret},
	}}
	twoDefaults := &types.HubConfig{LLMKeys: types.LLMKeysList{
		nil,
		{Name: "first-default", Provider: "anthropic", APIKey: "x", Default: true},
		{Name: "second-default", Provider: "openai", APIKey: "y", Default: true},
	}}
	for _, tc := range []struct {
		name          string
		cfg           *types.HubConfig
		record, claim string
		want          bool
	}{
		{"empty record matches named default", withDefault, "", lpAnthropicKey, true},
		{"named default record matches empty claw key", withDefault, lpAnthropicKey, "", true},
		{"empty matches empty with a default", withDefault, "", "", true},
		{"same name", withDefault, lpOpenAIKey, lpOpenAIKey, true},
		{"different names", withDefault, lpOpenAIKey, lpAnthropicKey, false},
		{"empty record is not a non-default key", withDefault, "", lpOpenAIKey, false},
		{"non-default record is not the empty name", withDefault, lpOpenAIKey, "", false},
		{"no default: empty matches nothing", noDefault, "", "", false},
		{"no default: empty is not a named key", noDefault, "", lpAnthropicKey, false},
		{"no default: named is not empty", noDefault, lpAnthropicKey, "", false},
		{"no default: same name", noDefault, lpAnthropicKey, lpAnthropicKey, true},
		{"nil config: empty matches nothing", nil, "", "", false},
		{"nil config: same name", nil, "legacy", "legacy", true},
		{"first default is the empty name", twoDefaults, "", "first-default", true},
		{"second default is not the empty name", twoDefaults, "", "second-default", false},
		{"unknown name without entry", withDefault, "legacy", "legacy", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := llmLimitKeyMatches(tc.cfg, tc.record, tc.claim); got != tc.want {
				t.Fatalf("llmLimitKeyMatches(%q, %q) = %v, want %v", tc.record, tc.claim, got, tc.want)
			}
		})
	}

	// Identity drift: the stored initial provider is openai while the claw
	// spends the anthropic key. The openai entry must follow providerKey(openai),
	// and a limit on the anthropic key must not surface as an openai entry.
	s := &Server{}
	retry := lpRegainAt(time.Hour)
	anthropicLimit := llmUsageLimitRecord{KeyID: lpAnthropicKey, Provider: "anthropic", Reason: types.LLMLimitUsage, RetryAt: retry}
	openaiLimit := llmUsageLimitRecord{KeyID: lpOpenAIKey, Provider: "openai", Reason: types.LLMLimitCredit, RetryAt: retry}
	if got := s.clawLimitedProviders(withDefault, []llmUsageLimitRecord{anthropicLimit}, lpAnthropicKey, lpAnthropicKey, []string{"openai"}); got != nil {
		t.Errorf("anthropic-key limit surfaced on a drifted openai claw: %s", lpJSON(got))
	}
	lpAssertEntries(t, "drifted openai claw, openai key limited",
		s.clawLimitedProviders(withDefault, []llmUsageLimitRecord{openaiLimit}, lpAnthropicKey, lpAnthropicKey, []string{"openai"}),
		[]types.ClawLimitedProvider{lpEntry("openai", retry, types.LLMLimitCredit, false)})
}

func TestClawLimitedProvidersTable(t *testing.T) {
	keys := lpKeys()
	cfg := &types.HubConfig{LLMKeys: keys}
	t1, t2 := lpRegainAt(time.Hour), lpRegainAt(2*time.Hour)
	released := time.Now().UTC().Add(-time.Minute)
	rec := func(keyID, reason string, retry time.Time) llmUsageLimitRecord {
		return llmUsageLimitRecord{KeyID: keyID, Reason: reason, RetryAt: retry, Message: lpProviderMessage, DetectedClawID: "lp-detector"}
	}
	releasedRec := func(keyID string) llmUsageLimitRecord {
		r := rec(keyID, types.LLMLimitUsage, t1)
		r.ReleasedAt = released
		return r
	}
	both := []string{"anthropic", "openai"}
	for _, tc := range []struct {
		name      string
		cfg       *types.HubConfig
		records   []llmUsageLimitRecord
		llmKey    string
		providers []string
		want      []types.ClawLimitedProvider
	}{
		{
			name: "extra provider limited is not active", cfg: cfg, llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{rec(lpOpenAIKey, types.LLMLimitUsage, t1)},
			want:    []types.ClawLimitedProvider{lpEntry("openai", t1, types.LLMLimitUsage, false)},
		},
		{
			name: "own key limited is active", cfg: cfg, llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{rec(lpAnthropicKey, types.LLMLimitCredit, t2)},
			want:    []types.ClawLimitedProvider{lpEntry("anthropic", t2, types.LLMLimitCredit, true)},
		},
		{
			name: "both keys limited follow the provider order", cfg: cfg, llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{rec(lpOpenAIKey, types.LLMLimitUsage, t1), rec(lpAnthropicKey, types.LLMLimitCredit, t2)},
			want: []types.ClawLimitedProvider{
				lpEntry("anthropic", t2, types.LLMLimitCredit, true),
				lpEntry("openai", t1, types.LLMLimitUsage, false),
			},
		},
		{
			name: "openai-key claw with anthropic extra", cfg: cfg, llmKey: lpOpenAIKey, providers: []string{"openai", "anthropic"},
			records: []llmUsageLimitRecord{rec(lpOpenAIKey, types.LLMLimitUsage, t1), rec(lpAnthropicKey, types.LLMLimitUsage, t2)},
			want: []types.ClawLimitedProvider{
				lpEntry("openai", t1, types.LLMLimitUsage, true),
				lpEntry("anthropic", t2, types.LLMLimitUsage, false),
			},
		},
		{
			name: "released records are ignored", cfg: cfg, llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{releasedRec(lpOpenAIKey), releasedRec(lpAnthropicKey)},
		},
		{
			name: "released record beside an active one on the same key", cfg: cfg, llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{releasedRec(""), rec(lpOpenAIKey, types.LLMLimitUsage, t2)},
			want:    []types.ClawLimitedProvider{lpEntry("openai", t2, types.LLMLimitUsage, false)},
		},
		{
			name: "limit on a key the claw does not use", cfg: cfg, llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{rec("someone-else", types.LLMLimitUsage, t1)},
		},
		{
			name: "provider without a key is skipped", cfg: cfg, llmKey: lpAnthropicKey, providers: []string{"anthropic", "fireworks"},
			records: []llmUsageLimitRecord{rec("fireworks", types.LLMLimitUsage, t1), rec("", types.LLMLimitUsage, t1)},
			want:    []types.ClawLimitedProvider{lpEntry("anthropic", t1, types.LLMLimitUsage, false)},
		},
		{
			name: "several provider keys: the exported first entry counts",
			cfg: &types.HubConfig{LLMKeys: types.LLMKeysList{
				keys[0],
				{Name: "oai-a", Provider: "openai", APIKey: "a"},
				{Name: "oai-b", Provider: "openai", APIKey: "b"},
			}},
			llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{rec("oai-a", types.LLMLimitUsage, t1)},
			want:    []types.ClawLimitedProvider{lpEntry("openai", t1, types.LLMLimitUsage, false)},
		},
		{
			name: "several provider keys: a limit on a key that is not exported is ignored",
			cfg: &types.HubConfig{LLMKeys: types.LLMKeysList{
				keys[0],
				{Name: "oai-a", Provider: "openai", APIKey: "a"},
				{Name: "oai-b", Provider: "openai", APIKey: "b"},
			}},
			llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{rec("oai-b", types.LLMLimitUsage, t1)},
		},
		{
			name: "provider key without an api key is skipped",
			cfg: &types.HubConfig{LLMKeys: types.LLMKeysList{
				keys[0],
				{Name: lpOpenAIKey, Provider: "openai"},
			}},
			llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{rec(lpOpenAIKey, types.LLMLimitUsage, t1)},
		},
		{
			name: "unknown reason is not passed through", cfg: cfg, llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{rec(lpOpenAIKey, "provider said: "+lpProviderMessage, t1)},
			want:    []types.ClawLimitedProvider{lpEntry("openai", t1, "", false)},
		},
		{
			name: "zero retry time is omitted", cfg: cfg, llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{rec(lpOpenAIKey, types.LLMLimitUsage, time.Time{})},
			want:    []types.ClawLimitedProvider{lpEntry("openai", time.Time{}, types.LLMLimitUsage, false)},
		},
		{
			name: "llm_key without an llm_keys entry is the initial provider's key", cfg: cfg, llmKey: "legacy-key", providers: both,
			records: []llmUsageLimitRecord{rec("legacy-key", types.LLMLimitUsage, t1)},
			want:    []types.ClawLimitedProvider{lpEntry("anthropic", t1, types.LLMLimitUsage, true)},
		},
		{
			name: "empty llm_key, limit recorded under the default key's name", cfg: cfg, llmKey: "", providers: both,
			records: []llmUsageLimitRecord{rec(lpAnthropicKey, types.LLMLimitUsage, t1)},
			// The latch compares names exactly, so this record does not park
			// the claw: the entry shows but is not active.
			want: []types.ClawLimitedProvider{lpEntry("anthropic", t1, types.LLMLimitUsage, false)},
		},
		{
			name: "named default llm_key, limit recorded under the empty name", cfg: cfg, llmKey: lpAnthropicKey, providers: both,
			records: []llmUsageLimitRecord{rec("", types.LLMLimitCredit, t1)},
			want:    []types.ClawLimitedProvider{lpEntry("anthropic", t1, types.LLMLimitCredit, false)},
		},
		{
			name: "the record under the claw's own name wins", cfg: cfg, llmKey: "", providers: both,
			records: []llmUsageLimitRecord{rec(lpAnthropicKey, types.LLMLimitCredit, t2), rec("", types.LLMLimitUsage, t1)},
			want:    []types.ClawLimitedProvider{lpEntry("anthropic", t1, types.LLMLimitUsage, true)},
		},
		{
			name: "without the own record the latest retry wins", cfg: cfg, llmKey: lpOpenAIKey, providers: both,
			records: []llmUsageLimitRecord{rec("", types.LLMLimitUsage, t1), rec(lpAnthropicKey, types.LLMLimitCredit, t2)},
			want:    []types.ClawLimitedProvider{lpEntry("anthropic", t2, types.LLMLimitCredit, false)},
		},
		{
			name: "no providers", cfg: cfg, llmKey: lpAnthropicKey,
			records: []llmUsageLimitRecord{rec(lpAnthropicKey, types.LLMLimitUsage, t1)},
		},
		{
			name: "no records", cfg: cfg, llmKey: lpAnthropicKey, providers: both,
		},
		{
			name: "nil config keeps the own key and skips extras", cfg: nil, llmKey: "k", providers: both,
			records: []llmUsageLimitRecord{rec("k", types.LLMLimitUsage, t1), rec(lpOpenAIKey, types.LLMLimitUsage, t1)},
			want:    []types.ClawLimitedProvider{lpEntry("anthropic", t1, types.LLMLimitUsage, true)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (&Server{}).clawLimitedProviders(tc.cfg, tc.records, tc.llmKey, tc.llmKey, tc.providers)
			if tc.want == nil && got != nil {
				t.Fatalf("limited_providers = %s, want none", lpJSON(got))
			}
			lpAssertEntries(t, tc.name, got, tc.want)
			if got != nil {
				lpAssertSafeEntries(t, []byte(`{"limited_providers":`+lpJSON(got)+`}`))
				if strings.Contains(lpJSON(got), "lp-") {
					t.Fatalf("entry leaks a key name, message or claw id: %s", lpJSON(got))
				}
			}
		})
	}
}

// T-A4.1 / AC4, end to end: a limit on the openai key, latched through the
// real path by a claw that spends it, leaves a claw holding openai only as an
// extra running: not parked, its delivery gate open, a queued dashboard message
// delivered over its socket, and openai listed as a non-active limit.
func TestClawLimitedProvidersMarksExtraInactive(t *testing.T) {
	s := lpServer(t, nil)
	const multi, openaiOwner = "lp-claw-multi", "lp-claw-openai-owner"
	lpInsertClaw(t, s, multi, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")
	lpInsertClaw(t, s, openaiOwner, lpOpenAIKey, "", "openai/gpt-5.5", "")
	insertPendingMessage(t, s.db, multi, "lp-dashboard-message", now())

	regainAt := lpRegainAt(2 * time.Hour)
	lpLatch(s, openaiOwner, types.LLMLimitUsage, regainAt)

	if got := limitedUntil(t, s, openaiOwner); got != regainAt.UnixMilli() {
		t.Fatalf("openai-key claw limited until %d, want %d", got, regainAt.UnixMilli())
	}
	if got := limitedUntil(t, s, multi); got != 0 {
		t.Fatalf("claw holding openai only as an extra was parked until %d", got)
	}
	if _, limited := s.clawLLMLimitBlock(multi); limited {
		t.Fatal("clawLLMLimitBlock reports the extra-only claw as limited")
	}

	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	clawWS := connectTestClaw(t, s, ts, multi)
	t.Cleanup(func() { _ = clawWS.Close(websocket.StatusNormalClosure, "done") })
	if got := readTestHubMessage(t, clawWS).Content; got != "lp-dashboard-message" {
		t.Fatalf("delivered %q, want the queued dashboard message", got)
	}
	waitForMessagesDelivered(t, s.db, multi, 1)
	cc := lpLiveConn(t, s, multi)
	if lpGateBlocked(cc) {
		t.Fatal("registration seeded the openai limit into the extra-only claw's delivery gate")
	}
	if s.noticeLLMLimitToUser(multi) {
		t.Fatal("a dashboard sender to the extra-only claw was told its message is queued behind a limit")
	}

	// A re-report on the same key walks the latch again with the claw live.
	s.llmLimitMu.Lock()
	record, _ := s.loadLLMUsageLimit(lpOpenAIKey)
	latched := s.latchClawsForLLMLimitLocked(lpOpenAIKey, record)
	s.llmLimitMu.Unlock()
	if !reflect.DeepEqual(latched, []string{openaiOwner}) {
		t.Fatalf("latch parked %v, want only %s", latched, openaiOwner)
	}
	if lpGateBlocked(cc) || limitedUntil(t, s, multi) != 0 {
		t.Fatal("re-latching the openai key parked the extra-only claw")
	}

	want := []types.ClawLimitedProvider{lpEntry("openai", regainAt, types.LLMLimitUsage, false)}
	list := lpListByID(t, s, "")
	lpAssertEntries(t, "list", list[multi].LimitedProviders, want)
	if list[multi].LLMLimitedUntil != nil {
		t.Fatalf("list llm_limited_until = %v for the extra-only claw", list[multi].LLMLimitedUntil)
	}
	if !reflect.DeepEqual(list[multi].LLMProviders, []string{"anthropic", "openai"}) {
		t.Fatalf("list llm_providers = %v", list[multi].LLMProviders)
	}
	detail := lpDetail(t, s, multi)
	lpAssertEntries(t, "detail", detail.LimitedProviders, want)
	if detail.LLMLimitedUntil != nil {
		t.Fatalf("detail llm_limited_until = %v for the extra-only claw", detail.LLMLimitedUntil)
	}
	raw := lpServe(t, s, http.MethodGet, "/api/claws/"+multi, "").Body.String()
	if strings.Contains(raw, "llm_limited_until") {
		t.Fatalf("detail carries llm_limited_until: %s", raw)
	}
	payload := lpLimitEndpoint(t, s, multi)
	if payload["limited"] != false {
		t.Fatalf("llm-limit limited = %v, want false", payload["limited"])
	}
	for _, field := range []string{"retry_at", "reason", "message", "provider"} {
		if _, ok := payload[field]; ok {
			t.Errorf("llm-limit of the extra-only claw carries the openai record's %q", field)
		}
	}
	entries := payload["limited_providers"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["provider"] != "openai" || entries[0].(map[string]any)["active"] != false {
		t.Fatalf("llm-limit limited_providers = %v", entries)
	}

	// The key's own claw is parked exactly as before, with an active entry.
	owner := lpDetail(t, s, openaiOwner)
	lpAssertEntries(t, "owner", owner.LimitedProviders, []types.ClawLimitedProvider{lpEntry("openai", regainAt, types.LLMLimitUsage, true)})
	if owner.LLMLimitedUntil == nil || !owner.LLMLimitedUntil.Equal(regainAt) {
		t.Fatalf("owner llm_limited_until = %v, want %v", owner.LLMLimitedUntil, regainAt)
	}
}

// T-A4.2: a limit on the claw's own key still parks it, and the entry for that
// provider is the active one; releasing it clears the park and the entry.
func TestClawLimitedProvidersActiveProviderPauses(t *testing.T) {
	s := lpServer(t, nil)
	const multi, openaiOwner = "lp-claw-multi", "lp-claw-openai-owner"
	lpInsertClaw(t, s, multi, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")
	lpInsertClaw(t, s, openaiOwner, lpOpenAIKey, `["openai"]`, "openai/gpt-5.5", "")
	cc := lpBusyConn(s, multi)
	ownerConn := lpBusyConn(s, openaiOwner)

	openaiAt := lpRegainAt(time.Hour)
	lpLatch(s, openaiOwner, types.LLMLimitUsage, openaiAt)
	if !lpGateBlocked(ownerConn) {
		t.Fatal("openai-key claw accepts delivery while its own key is capped")
	}
	lpAssertEntries(t, "openai owner", lpDetail(t, s, openaiOwner).LimitedProviders,
		[]types.ClawLimitedProvider{lpEntry("openai", openaiAt, types.LLMLimitUsage, true)})

	anthropicAt := lpRegainAt(3 * time.Hour)
	s.handleLLMUsageLimit(cc, multi, types.LLMUsageLimit{Reason: types.LLMLimitCredit, RegainAt: anthropicAt, Message: lpProviderMessage})
	if got := limitedUntil(t, s, multi); got != anthropicAt.UnixMilli() {
		t.Fatalf("multi-provider claw limited until %d, want %d (its own key)", got, anthropicAt.UnixMilli())
	}
	if !lpGateBlocked(cc) {
		t.Fatal("multi-provider claw accepts delivery while its own key is capped")
	}
	detail := lpDetail(t, s, multi)
	lpAssertEntries(t, "parked multi", detail.LimitedProviders, []types.ClawLimitedProvider{
		lpEntry("anthropic", anthropicAt, types.LLMLimitCredit, true),
		lpEntry("openai", openaiAt, types.LLMLimitUsage, false),
	})
	if detail.LLMLimitedUntil == nil || !detail.LLMLimitedUntil.Equal(*detail.LimitedProviders[0].RetryAt) {
		t.Fatalf("llm_limited_until %v does not match the active entry %v", detail.LLMLimitedUntil, detail.LimitedProviders[0].RetryAt)
	}

	s.releaseLLMUsageLimit(lpAnthropicKey, "test release", false)
	if limitedUntil(t, s, multi) != 0 || lpGateBlocked(cc) {
		t.Fatal("releasing the own key left the multi-provider claw parked")
	}
	lpAssertEntries(t, "released multi", lpDetail(t, s, multi).LimitedProviders,
		[]types.ClawLimitedProvider{lpEntry("openai", openaiAt, types.LLMLimitUsage, false)})

	s.releaseLLMUsageLimit(lpOpenAIKey, "test release", false)
	if got := lpDetail(t, s, multi).LimitedProviders; got != nil {
		t.Fatalf("limited_providers after every release = %s", lpJSON(got))
	}
	if lpGateBlocked(ownerConn) || limitedUntil(t, s, openaiOwner) != 0 {
		t.Fatal("releasing the openai key left its claw parked")
	}
}

// lpBusyConn registers an in-memory connection for an existing claw row. It is
// mid-turn, so a release queues its wake instead of writing to the socket the
// test does not have; the delivery gate it reads is unaffected by that.
func lpBusyConn(s *Server, clawID string) *clawConn {
	cc := &clawConn{id: clawID, tenantID: "test-tenant-id", awaitingResponse: true}
	s.mu.Lock()
	s.claws[clawID] = cc
	s.mu.Unlock()
	return cc
}

// T-A4.3 (A-D5, AC4): the latch parks the claws that spend the key and only
// those; a single-provider claw behaves exactly as before.
func TestLLMUsageLimitDoesNotParkExtraOnlyClaws(t *testing.T) {
	s := lpServer(t, nil)
	const (
		openaiA = "lp-openai-a"
		openaiB = "lp-openai-b"
		extra   = "lp-extra-only"
		single  = "lp-single-anthropic"
	)
	lpInsertClaw(t, s, openaiA, lpOpenAIKey, "", "openai/gpt-5.5", "")
	lpInsertClaw(t, s, openaiB, lpOpenAIKey, `["openai","anthropic"]`, "openai/gpt-5.5", "")
	lpInsertClaw(t, s, extra, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")
	lpInsertClaw(t, s, single, lpAnthropicKey, "", "anthropic/claude-sonnet-4-6", "")
	conns := map[string]*clawConn{}
	for _, id := range []string{openaiA, openaiB, extra, single} {
		conns[id] = lpBusyConn(s, id)
	}

	openaiAt := lpRegainAt(time.Hour)
	s.handleLLMUsageLimit(conns[openaiA], openaiA, types.LLMUsageLimit{Reason: types.LLMLimitUsage, RegainAt: openaiAt, Message: lpProviderMessage})
	for id, wantParked := range map[string]bool{openaiA: true, openaiB: true, extra: false, single: false} {
		if parked := limitedUntil(t, s, id) != 0; parked != wantParked {
			t.Errorf("claw %s parked=%v after the openai limit, want %v", id, parked, wantParked)
		}
		if blocked := lpGateBlocked(conns[id]); blocked != wantParked {
			t.Errorf("claw %s delivery gate blocked=%v after the openai limit, want %v", id, blocked, wantParked)
		}
	}
	if hubNotices(t, s, extra, "%out of allowance%") != nil || hubNotices(t, s, single, "%out of allowance%") != nil {
		t.Error("an anthropic-key claw got a pause notice for the openai limit")
	}

	list := lpListByID(t, s, "")
	lpAssertEntries(t, "openai-b", list[openaiB].LimitedProviders, []types.ClawLimitedProvider{lpEntry("openai", openaiAt, types.LLMLimitUsage, true)})
	lpAssertEntries(t, "extra", list[extra].LimitedProviders, []types.ClawLimitedProvider{lpEntry("openai", openaiAt, types.LLMLimitUsage, false)})
	if got := list[single]; got.LimitedProviders != nil || got.LLMLimitedUntil != nil || !reflect.DeepEqual(got.LLMProviders, []string{"anthropic"}) {
		t.Fatalf("single-provider claw after an openai limit: providers=%v limited=%s until=%v", got.LLMProviders, lpJSON(got.LimitedProviders), got.LLMLimitedUntil)
	}

	// A limit on the anthropic key parks the single-provider claw as before
	// and, now, the multi-provider claw that spends that key.
	anthropicAt := lpRegainAt(2 * time.Hour)
	lpLatch(s, single, types.LLMLimitUsage, anthropicAt)
	for id, wantParked := range map[string]bool{openaiA: true, openaiB: true, extra: true, single: true} {
		if blocked := lpGateBlocked(conns[id]); blocked != wantParked {
			t.Errorf("claw %s delivery gate blocked=%v with both keys capped, want %v", id, blocked, wantParked)
		}
	}
	list = lpListByID(t, s, "")
	lpAssertEntries(t, "single", list[single].LimitedProviders, []types.ClawLimitedProvider{lpEntry("anthropic", anthropicAt, types.LLMLimitUsage, true)})
	lpAssertEntries(t, "openai-b with anthropic extra", list[openaiB].LimitedProviders, []types.ClawLimitedProvider{
		lpEntry("openai", openaiAt, types.LLMLimitUsage, true),
		lpEntry("anthropic", anthropicAt, types.LLMLimitUsage, false),
	})
	if limitedUntil(t, s, openaiB) != openaiAt.UnixMilli() {
		t.Fatal("the anthropic limit moved the deadline of a claw holding anthropic only as an extra")
	}

	// Releasing the openai key frees its claws and leaves the anthropic park.
	s.releaseLLMUsageLimit(lpOpenAIKey, "test release", false)
	for id, wantParked := range map[string]bool{openaiA: false, openaiB: false, extra: true, single: true} {
		if blocked := lpGateBlocked(conns[id]); blocked != wantParked {
			t.Errorf("claw %s delivery gate blocked=%v after the openai release, want %v", id, blocked, wantParked)
		}
	}
	list = lpListByID(t, s, "")
	lpAssertEntries(t, "extra after openai release", list[extra].LimitedProviders, []types.ClawLimitedProvider{lpEntry("anthropic", anthropicAt, types.LLMLimitUsage, true)})
	if list[openaiA].LimitedProviders != nil {
		t.Fatalf("openai-a still lists %s after its key was released", lpJSON(list[openaiA].LimitedProviders))
	}
}

// T-A4.5: list and detail on the single-connection test server, with NULL and
// stored provider sets, safe entries and view filtering.
func TestClawListAndDetailExposeProviders(t *testing.T) {
	s := lpServer(t, &types.AuthConfig{Access: &types.AccessConfig{ViewRequiresTags: []string{"owner={user}"}}})
	claws := []struct{ id, key, providers, model, tags string }{
		{"lp-list-multi", lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", `["owner=bob"]`},
		{"lp-list-null-anthropic", lpAnthropicKey, "", "anthropic/claude-sonnet-4-6", `["owner=bob"]`},
		{"lp-list-null-openai", lpOpenAIKey, "", "openai/gpt-5.5", `["owner=bob"]`},
		{"lp-list-default-key", "", "", "", `["owner=bob"]`},
		{"lp-list-hidden", lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", `["owner=alice"]`},
	}
	for _, c := range claws {
		lpInsertClaw(t, s, c.id, c.key, c.providers, c.model, c.tags)
	}
	openaiAt := lpRegainAt(time.Hour)
	lpLatch(s, "lp-list-null-openai", types.LLMLimitCredit, openaiAt)

	wantProviders := map[string][]string{
		"lp-list-multi":          {"anthropic", "openai"},
		"lp-list-null-anthropic": {"anthropic"},
		"lp-list-null-openai":    {"openai"},
		"lp-list-default-key":    {"anthropic"},
	}
	wantLimited := map[string][]types.ClawLimitedProvider{
		"lp-list-multi":       {lpEntry("openai", openaiAt, types.LLMLimitCredit, false)},
		"lp-list-null-openai": {lpEntry("openai", openaiAt, types.LLMLimitCredit, true)},
	}

	for _, login := range []string{"", "bob"} {
		list := lpListByID(t, s, login)
		if _, ok := list["lp-list-hidden"]; ok == (login == "bob") {
			t.Errorf("login %q: hidden claw listed=%v", login, ok)
		}
		for id, providers := range wantProviders {
			got, ok := list[id]
			if !ok {
				t.Fatalf("login %q: claw %s missing from the list", login, id)
			}
			if !reflect.DeepEqual(got.LLMProviders, providers) {
				t.Errorf("login %q: %s llm_providers = %v, want %v", login, id, got.LLMProviders, providers)
			}
			lpAssertEntries(t, "list "+id, got.LimitedProviders, wantLimited[id])
			detail := lpDetail(t, s, id)
			if !reflect.DeepEqual(detail.LLMProviders, providers) {
				t.Errorf("%s detail llm_providers = %v, want %v", id, detail.LLMProviders, providers)
			}
			lpAssertEntries(t, "detail "+id, detail.LimitedProviders, wantLimited[id])
		}
	}

	rec := lpServe(t, s, http.MethodGet, "/api/claws/lp-list-hidden", "bob")
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "openai") || strings.Contains(rec.Body.String(), "limited_providers") {
		t.Fatalf("invisible claw detail: %d %s", rec.Code, rec.Body.String())
	}
	rec = lpServe(t, s, http.MethodGet, "/api/claws/lp-list-hidden/llm-limit", "bob")
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "limited_providers") {
		t.Fatalf("invisible claw llm-limit: %d %s", rec.Code, rec.Body.String())
	}
	// alice sees only her claw, with its providers.
	alice := lpListByID(t, s, "alice")
	if len(alice) != 1 {
		t.Fatalf("alice sees %d claws, want 1", len(alice))
	}
	lpAssertEntries(t, "alice hidden", alice["lp-list-hidden"].LimitedProviders, []types.ClawLimitedProvider{lpEntry("openai", openaiAt, types.LLMLimitCredit, false)})
}

// T-A4.6: the endpoint lists the claw's limited providers, and DELETE releases
// only the claw's own key.
func TestClawLLMLimitEndpointLimitedProviders(t *testing.T) {
	s := lpServer(t, nil)
	const multi, openaiOwner = "lp-endpoint-multi", "lp-endpoint-openai"
	lpInsertClaw(t, s, multi, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")
	lpInsertClaw(t, s, openaiOwner, lpOpenAIKey, "", "openai/gpt-5.5", "")

	if payload := lpLimitEndpoint(t, s, multi); payload["limited_providers"] != nil {
		t.Fatalf("llm-limit carries limited_providers with no limit: %v", payload)
	}
	openaiAt, anthropicAt := lpRegainAt(time.Hour), lpRegainAt(2*time.Hour)
	lpLatch(s, openaiOwner, types.LLMLimitUsage, openaiAt)
	lpLatch(s, multi, types.LLMLimitCredit, anthropicAt)

	payload := lpLimitEndpoint(t, s, multi)
	if payload["limited"] != true || payload["reason"] != types.LLMLimitCredit || payload["provider"] != "anthropic" {
		t.Fatalf("llm-limit existing fields changed: %v", payload)
	}
	got := lpDecode[struct {
		LimitedProviders []types.ClawLimitedProvider `json:"limited_providers"`
	}](t, lpServe(t, s, http.MethodGet, "/api/claws/"+multi+"/llm-limit", ""))
	lpAssertEntries(t, "llm-limit", got.LimitedProviders, []types.ClawLimitedProvider{
		lpEntry("anthropic", anthropicAt, types.LLMLimitCredit, true),
		lpEntry("openai", openaiAt, types.LLMLimitUsage, false),
	})

	if rec := lpServe(t, s, http.MethodDelete, "/api/claws/"+multi+"/llm-limit", ""); rec.Code != http.StatusOK {
		t.Fatalf("DELETE llm-limit: %d %s", rec.Code, rec.Body.String())
	}
	if record, ok := s.loadLLMUsageLimit(lpAnthropicKey); !ok || record.Active() {
		t.Fatal("DELETE did not release the claw's own key")
	}
	if record, ok := s.loadLLMUsageLimit(lpOpenAIKey); !ok || !record.Active() {
		t.Fatal("DELETE on the multi-provider claw released the openai key it holds only as an extra")
	}
	if limitedUntil(t, s, openaiOwner) == 0 {
		t.Fatal("DELETE on the multi-provider claw unparked the openai-key claw")
	}
	payload = lpLimitEndpoint(t, s, multi)
	if payload["limited"] != false {
		t.Fatalf("llm-limit after DELETE: %v", payload)
	}
	entries, _ := payload["limited_providers"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["provider"] != "openai" || entries[0].(map[string]any)["active"] != false {
		t.Fatalf("llm-limit after DELETE limited_providers = %v", payload["limited_providers"])
	}
}

// T-A4.7: released records are not listed, and a limit the scheduler lets
// expire disappears with the release.
func TestClawLimitedProvidersSkipsReleased(t *testing.T) {
	s := lpServer(t, nil)
	const multi = "lp-released-multi"
	lpInsertClaw(t, s, multi, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")

	if err := s.storeLLMUsageLimit(llmUsageLimitRecord{
		KeyID: lpOpenAIKey, Provider: "openai", Reason: types.LLMLimitUsage, Message: lpProviderMessage,
		RetryAt: lpRegainAt(time.Hour), DetectedAt: now(), ReleasedAt: now(),
	}); err != nil {
		t.Fatal(err)
	}
	if got := lpDetail(t, s, multi).LimitedProviders; got != nil {
		t.Fatalf("released record listed: %s", lpJSON(got))
	}
	if payload := lpLimitEndpoint(t, s, multi); payload["limited_providers"] != nil {
		t.Fatalf("llm-limit lists a released record: %v", payload)
	}

	// Due now: the record is still active until the scheduler releases it.
	expired := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	if err := s.storeLLMUsageLimit(llmUsageLimitRecord{
		KeyID: lpOpenAIKey, Provider: "openai", Reason: types.LLMLimitUsage, Message: lpProviderMessage,
		RetryAt: expired, DetectedAt: now(),
	}); err != nil {
		t.Fatal(err)
	}
	lpAssertEntries(t, "due", lpDetail(t, s, multi).LimitedProviders, []types.ClawLimitedProvider{lpEntry("openai", expired, types.LLMLimitUsage, false)})
	s.releaseDueLLMUsageLimits()
	if got := lpDetail(t, s, multi).LimitedProviders; got != nil {
		t.Fatalf("expired limit still listed after the scheduler released it: %s", lpJSON(got))
	}
	if got := lpListByID(t, s, "")[multi].LimitedProviders; got != nil {
		t.Fatalf("list shows an expired limit: %s", lpJSON(got))
	}
}

// T-A4.8: MCP list_claws/get_claw carry the same provider fields as REST, safely
// and within the tenant.
func TestFactoryMCPListClawsCarriesProvidersSafely(t *testing.T) {
	s, token := factoryMCPFixture(t)
	s.mu.Lock()
	s.hubCfg.LLMKeys = lpKeys()
	s.mu.Unlock()
	for _, id := range []string{"mcp-claw", "other-claw"} {
		if _, err := s.db.Exec(`UPDATE claws SET llm_key=?, llm_providers=?, default_model=? WHERE id=?`,
			lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", id); err != nil {
			t.Fatal(err)
		}
	}
	retryAt := lpRegainAt(time.Hour)
	if err := s.storeLLMUsageLimit(llmUsageLimitRecord{
		KeyID: lpOpenAIKey, Provider: "openai", Reason: types.LLMLimitUsage, Message: lpProviderMessage,
		RegainAt: retryAt, RetryAt: retryAt, DetectedAt: now(), DetectedClawID: "other-claw",
	}); err != nil {
		t.Fatal(err)
	}
	session, ctx := factoryMCPClient(t, s, token.Token)

	listText := factoryMCPText(t, factoryMCPCall(t, ctx, session, "list_claws", map[string]any{}, false))
	getText := factoryMCPText(t, factoryMCPCall(t, ctx, session, "get_claw", map[string]any{"claw_id": "mcp-claw"}, false))
	for _, text := range []string{listText, getText} {
		lpAssertSafePayload(t, []byte(text))
		if strings.Contains(text, "other-claw") {
			t.Fatalf("MCP payload names the detecting claw of another tenant: %s", text)
		}
	}
	var listed []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(listText), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("list_claws tenant visibility: %s", listText)
	}
	var fromGet map[string]json.RawMessage
	if err := json.Unmarshal([]byte(getText), &fromGet); err != nil {
		t.Fatal(err)
	}
	restRec := lpServe(t, s, http.MethodGet, "/api/claws/mcp-claw", "")
	fromREST := lpDecode[map[string]json.RawMessage](t, restRec)
	want := []types.ClawLimitedProvider{lpEntry("openai", retryAt, types.LLMLimitUsage, false)}
	for label, doc := range map[string]map[string]json.RawMessage{"list_claws": listed[0], "get_claw": fromGet, "REST": fromREST} {
		var providers []string
		var limited []types.ClawLimitedProvider
		if err := json.Unmarshal(doc["llm_providers"], &providers); err != nil || !reflect.DeepEqual(providers, []string{"anthropic", "openai"}) {
			t.Errorf("%s llm_providers = %s", label, doc["llm_providers"])
		}
		if err := json.Unmarshal(doc["limited_providers"], &limited); err != nil {
			t.Fatalf("%s limited_providers = %s: %v", label, doc["limited_providers"], err)
		}
		lpAssertEntries(t, label, limited, want)
		if string(doc["limited_providers"]) != string(fromREST["limited_providers"]) {
			t.Errorf("%s limited_providers %s differ from REST %s", label, doc["limited_providers"], fromREST["limited_providers"])
		}
		var fields []string
		var entries []map[string]any
		_ = json.Unmarshal(doc["limited_providers"], &entries)
		for field := range entries[0] {
			fields = append(fields, field)
		}
		sort.Strings(fields)
		if !reflect.DeepEqual(fields, []string{"active", "provider", "reason", "retry_at"}) {
			t.Errorf("%s limited_providers fields = %v", label, fields)
		}
	}
	if text := factoryMCPText(t, factoryMCPCall(t, ctx, session, "get_claw", map[string]any{"claw_id": "other-claw"}, true)); strings.Contains(text, "limited_providers") || strings.Contains(text, "openai") {
		t.Fatalf("get_claw of another tenant's claw leaks providers: %s", text)
	}
}

// Latch, re-report and release on the openai key race list, detail and
// llm-limit reads on the single DB connection. Run with -race: no deadlock,
// and the claw that holds openai only as an extra is never parked or shown an
// active openai limit.
func TestClawLimitedProvidersConcurrentLatchAndReads(t *testing.T) {
	s := lpServer(t, nil)
	const multi, openaiOwner = "lp-race-multi", "lp-race-openai"
	lpInsertClaw(t, s, multi, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")
	lpInsertClaw(t, s, openaiOwner, lpOpenAIKey, "", "openai/gpt-5.5", "")
	for i := range 3 {
		lpInsertClaw(t, s, "lp-race-filler-"+string(rune('a'+i)), lpAnthropicKey, "", "", "")
	}
	multiConn := lpBusyConn(s, multi)
	ownerConn := lpBusyConn(s, openaiOwner)

	var wg sync.WaitGroup
	errs := make(chan string, 64)
	report := func(format string, args ...any) {
		select {
		case errs <- fmt.Sprintf(format, args...):
		default:
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 15 {
			s.handleLLMUsageLimit(ownerConn, openaiOwner, types.LLMUsageLimit{Reason: types.LLMLimitUsage, RegainAt: lpRegainAt(time.Hour), Message: lpProviderMessage})
			s.releaseLLMUsageLimit(lpOpenAIKey, "test release", false)
		}
	}()
	check := func(c types.Claw, where string) {
		if c.LLMLimitedUntil != nil {
			report("%s: extra-only claw parked until %v", where, c.LLMLimitedUntil)
		}
		for _, e := range c.LimitedProviders {
			if e.Provider != "openai" || e.Active {
				report("%s: unexpected entry %s", where, lpJSON(e))
			}
		}
	}
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 15 {
				for _, path := range []string{"/api/claws", "/api/claws/" + multi, "/api/claws/" + multi + "/llm-limit"} {
					req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(context.WithValue(context.Background(), ctxTenantKey{}, "test-tenant-id"))
					rec := httptest.NewRecorder()
					switch path {
					case "/api/claws":
						s.handleClaws(rec, req)
						var list []types.Claw
						_ = json.Unmarshal(rec.Body.Bytes(), &list)
						for _, c := range list {
							if c.ID == multi {
								check(c, "list")
							}
						}
					case "/api/claws/" + multi:
						req.SetPathValue("id", multi)
						s.handleClawDetail(rec, req)
						var c types.Claw
						_ = json.Unmarshal(rec.Body.Bytes(), &c)
						check(c, "detail")
					default:
						s.handleClawSubresource(rec, req)
						var p struct {
							Limited          bool                        `json:"limited"`
							LimitedProviders []types.ClawLimitedProvider `json:"limited_providers"`
						}
						_ = json.Unmarshal(rec.Body.Bytes(), &p)
						if p.Limited {
							report("llm-limit: extra-only claw reported limited")
						}
						check(types.Claw{LimitedProviders: p.LimitedProviders}, "llm-limit")
					}
					if rec.Code != http.StatusOK {
						report("%s: status %d", path, rec.Code)
					}
				}
				if lpGateBlocked(multiConn) {
					report("extra-only claw delivery gate closed")
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("concurrent latch/release and reads deadlocked on the single DB connection")
	}
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	if limitedUntil(t, s, multi) != 0 {
		t.Fatal("extra-only claw ended parked")
	}
}

// lpAssertEverySurface checks the list, detail and llm-limit views of one
// claw against the same limited_providers entries and park state.
func lpAssertEverySurface(t *testing.T, s *Server, clawID, label string, want []types.ClawLimitedProvider, parkedUntil time.Time, parkReason string) {
	t.Helper()
	list := lpListByID(t, s, "")
	lpAssertEntries(t, label+" list", list[clawID].LimitedProviders, want)
	detail := lpDetail(t, s, clawID)
	lpAssertEntries(t, label+" detail", detail.LimitedProviders, want)
	for view, until := range map[string]*time.Time{"list": list[clawID].LLMLimitedUntil, "detail": detail.LLMLimitedUntil} {
		if parkedUntil.IsZero() != (until == nil) || (until != nil && !until.Equal(parkedUntil)) {
			t.Fatalf("%s %s llm_limited_until = %v, want %v", label, view, until, parkedUntil)
		}
	}
	payload := lpLimitEndpoint(t, s, clawID)
	if payload["limited"] != !parkedUntil.IsZero() || (parkReason != "" && payload["reason"] != parkReason) {
		t.Fatalf("%s llm-limit limited=%v reason=%v, want limited=%v reason=%q", label, payload["limited"], payload["reason"], !parkedUntil.IsZero(), parkReason)
	}
	if parkReason == "" {
		if _, ok := payload["reason"]; ok {
			t.Fatalf("%s llm-limit carries reason %v for an unparked claw", label, payload["reason"])
		}
	}
	var entries []types.ClawLimitedProvider
	if raw, ok := payload["limited_providers"]; ok {
		b, _ := json.Marshal(raw)
		if err := json.Unmarshal(b, &entries); err != nil {
			t.Fatal(err)
		}
	}
	lpAssertEntries(t, label+" llm-limit", entries, want)
}

// T-B5.5: Active is the record the claw's effective limit key (limit_key,
// else llm_key) parks it on, while llm_key stays the identity source. The
// same answer on list, detail and the llm-limit endpoint.
func TestClawLimitedProviderActiveIsEffectiveKey(t *testing.T) {
	s := lpServer(t, nil)
	const multi, openaiOwner, anthropicOwner = "lp-claw-multi", "lp-claw-openai-owner", "lp-claw-anthropic-owner"
	lpInsertClaw(t, s, multi, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")
	lpInsertClaw(t, s, openaiOwner, lpOpenAIKey, `["openai"]`, "openai/gpt-5.5", "")
	lpInsertClaw(t, s, anthropicOwner, lpAnthropicKey, `["anthropic"]`, "anthropic/claude-sonnet-4-6", "")
	cc := lpBusyConn(s, multi)

	openaiAt := lpRegainAt(time.Hour)
	lpLatch(s, openaiOwner, types.LLMLimitUsage, openaiAt)
	lpAssertEverySurface(t, s, multi, "on default anthropic",
		[]types.ClawLimitedProvider{lpEntry("openai", openaiAt, types.LLMLimitUsage, false)}, time.Time{}, "")
	if lpGateBlocked(cc) {
		t.Fatal("openai limit paused the claw running on its default anthropic model")
	}

	// The session switches to openai/gpt-5.5.
	if !s.setClawLimitProvider(cc, multi, "openai") {
		t.Fatal("setClawLimitProvider(openai) rejected a provider in the claw's set")
	}
	if !lpGateBlocked(cc) {
		t.Fatal("claw running on the limited openai key accepts delivery")
	}
	lpAssertEverySurface(t, s, multi, "on openai",
		[]types.ClawLimitedProvider{lpEntry("openai", openaiAt, types.LLMLimitUsage, true)}, openaiAt, types.LLMLimitUsage)

	// A limit on the claw's own llm_key is not the active one while it runs on openai.
	anthropicAt := lpRegainAt(3 * time.Hour)
	lpLatch(s, anthropicOwner, types.LLMLimitCredit, anthropicAt)
	lpAssertEverySurface(t, s, multi, "on openai, both limited", []types.ClawLimitedProvider{
		lpEntry("anthropic", anthropicAt, types.LLMLimitCredit, false),
		lpEntry("openai", openaiAt, types.LLMLimitUsage, true),
	}, openaiAt, types.LLMLimitUsage)

	// Back on the default model: the anthropic record parks it and is active.
	if !s.setClawLimitProvider(cc, multi, "anthropic") {
		t.Fatal("setClawLimitProvider(anthropic) rejected the claw's initial provider")
	}
	lpAssertEverySurface(t, s, multi, "back on anthropic", []types.ClawLimitedProvider{
		lpEntry("anthropic", anthropicAt, types.LLMLimitCredit, true),
		lpEntry("openai", openaiAt, types.LLMLimitUsage, false),
	}, anthropicAt, types.LLMLimitCredit)

	s.releaseLLMUsageLimit(lpAnthropicKey, "test release", false)
	lpAssertEverySurface(t, s, multi, "anthropic released",
		[]types.ClawLimitedProvider{lpEntry("openai", openaiAt, types.LLMLimitUsage, false)}, time.Time{}, "")
	if lpGateBlocked(cc) {
		t.Fatal("releasing the anthropic key left the claw on anthropic parked")
	}
}
