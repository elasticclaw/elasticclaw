package hub

import (
	"context"
	"database/sql"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

// lkLimitKey reads claws.limit_key; ok is false for NULL.
func lkLimitKey(t *testing.T, s *Server, clawID string) (string, bool) {
	t.Helper()
	var key sql.NullString
	if err := s.db.QueryRow(`SELECT limit_key FROM claws WHERE id=?`, clawID).Scan(&key); err != nil {
		t.Fatalf("read limit_key of %s: %v", clawID, err)
	}
	return key.String, key.Valid
}

func lkAssertLimitKey(t *testing.T, s *Server, clawID, want string, wantNull bool) {
	t.Helper()
	got, valid := lkLimitKey(t, s, clawID)
	if wantNull {
		if valid {
			t.Fatalf("claw %s limit_key = %q, want NULL", clawID, got)
		}
		return
	}
	if !valid || got != want {
		t.Fatalf("claw %s limit_key = %q (valid=%v), want %q", clawID, got, valid, want)
	}
}

// lkSendHeartbeat writes one heartbeat reporting provider and returns once the
// hub has processed it: last_seen is written after the provider is observed,
// so clearing it first and waiting for it to come back is an ordering barrier.
func lkSendHeartbeat(t *testing.T, s *Server, conn *websocket.Conn, clawID, provider string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE claws SET last_seen=NULL WHERE id=?`, clawID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, conn, types.WSMessage{Type: "heartbeat", Payload: map[string]any{"gateway_healthy": true, "model_provider": provider}}); err != nil {
		t.Fatalf("write heartbeat: %v", err)
	}
	eventuallyWatchdog(t, func() bool {
		var seen sql.NullString
		_ = s.db.QueryRow(`SELECT last_seen FROM claws WHERE id=?`, clawID).Scan(&seen)
		return seen.Valid
	}, "heartbeat processed")
}

// T-B5.1: the key identity a claw's session spends on each provider.
func TestClawProviderKeyIdentity(t *testing.T) {
	cfg := &types.HubConfig{LLMKeys: lpKeys()}
	keys := lpKeys()
	for _, tc := range []struct {
		name      string
		cfg       *types.HubConfig
		llmKey    string
		providers []string
		provider  string
		want      string
		ok        bool
	}{
		{"initial provider uses the claw's own key", cfg, lpAnthropicKey, []string{"anthropic", "openai"}, "anthropic", lpAnthropicKey, true},
		{"extra provider uses its provider key", cfg, lpAnthropicKey, []string{"anthropic", "openai"}, "openai", lpOpenAIKey, true},
		{"openai claw initial", cfg, lpOpenAIKey, []string{"openai", "anthropic"}, "openai", lpOpenAIKey, true},
		{"openai claw anthropic extra", cfg, lpOpenAIKey, []string{"openai", "anthropic"}, "anthropic", lpAnthropicKey, true},
		{"drift: initial openai on an anthropic key uses the openai key", cfg, lpAnthropicKey, []string{"openai"}, "openai", lpOpenAIKey, true},
		{"drift: anthropic extra resolves to the claw's key", cfg, lpAnthropicKey, []string{"openai", "anthropic"}, "anthropic", lpAnthropicKey, true},
		{"llm_key without an llm_keys entry is the initial provider's key", cfg, "legacy-key", []string{"anthropic", "openai"}, "anthropic", "legacy-key", true},
		{"empty llm_key on the default key's provider stays empty", cfg, "", []string{"anthropic", "openai"}, "anthropic", "", true},
		{"empty llm_key, initial provider not the default key's", cfg, "", []string{"openai", "anthropic"}, "openai", lpOpenAIKey, true},
		{"provider without a key", cfg, lpAnthropicKey, []string{"anthropic", "fireworks"}, "fireworks", "", false},
		{"empty provider", cfg, lpAnthropicKey, []string{"anthropic"}, "", "", false},
		{"several provider keys use the exported first", &types.HubConfig{LLMKeys: types.LLMKeysList{
			keys[0],
			{Name: "oai-a", Provider: "openai", APIKey: "sk-test-openai"},
			{Name: "oai-b", Provider: "openai", APIKey: "sk-test-openai"},
		}}, lpAnthropicKey, []string{"anthropic", "openai"}, "openai", "oai-a", true},
		{"provider key without an api key", &types.HubConfig{LLMKeys: types.LLMKeysList{
			keys[0],
			{Name: lpOpenAIKey, Provider: "openai"},
		}}, lpAnthropicKey, []string{"anthropic", "openai"}, "openai", "", false},
		{"nil config keeps the own key", nil, "k", []string{"anthropic", "openai"}, "anthropic", "k", true},
		{"nil config has no extra key", nil, "k", []string{"anthropic", "openai"}, "openai", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := clawProviderKeyIdentity(tc.cfg, tc.llmKey, tc.providers, tc.provider)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("clawProviderKeyIdentity(%q, %v, %q) = (%q, %v), want (%q, %v)", tc.llmKey, tc.providers, tc.provider, got, ok, tc.want, tc.ok)
			}
		})
	}

	// Stored form: an identity naming the claw's own llm_key (also through the
	// empty default name) is NULL, every other identity is stored as is, and a
	// provider outside the set or without a key changes nothing.
	s := lpServer(t, nil)
	for _, tc := range []struct {
		id, llmKey, providers, model, provider string
		want                                   string
		wantNull, wantOK                       bool
	}{
		{"lk-store-own", lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "anthropic", "", true, true},
		{"lk-store-extra", lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "openai", lpOpenAIKey, false, true},
		{"lk-store-default-name", "", `["openai","anthropic"]`, "openai/gpt-5.5", "anthropic", "", true, true},
		{"lk-store-drift", lpAnthropicKey, `["openai"]`, "openai/gpt-5.5", "openai", lpOpenAIKey, false, true},
		{"lk-store-outside", lpAnthropicKey, `["anthropic"]`, "anthropic/claude-sonnet-4-6", "openai", "", true, false},
		{"lk-store-unknown", lpAnthropicKey, `["anthropic","fireworks"]`, "anthropic/claude-sonnet-4-6", "fireworks", "", true, false},
	} {
		lpInsertClaw(t, s, tc.id, tc.llmKey, tc.providers, tc.model, "")
		if got := s.setClawLimitProvider(nil, tc.id, tc.provider); got != tc.wantOK {
			t.Errorf("%s: setClawLimitProvider(%q) = %v, want %v", tc.id, tc.provider, got, tc.wantOK)
		}
		lkAssertLimitKey(t, s, tc.id, tc.want, tc.wantNull)
	}
}

// T-B5.2: the heartbeat's model_provider moves the claw's limit key, which
// parks the claw on a limited provider and unparks it (draining its queue)
// when the session moves off; untrusted values outside the set are ignored.
func TestLimitKeyFollowsHeartbeatProvider(t *testing.T) {
	s := lpServer(t, nil)
	const multi, openaiOwner = "lk-claw-multi", "lk-claw-openai-owner"
	lpInsertClaw(t, s, multi, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")
	lpInsertClaw(t, s, openaiOwner, lpOpenAIKey, `["openai"]`, "openai/gpt-5.5", "")
	regainAt := lpRegainAt(2 * time.Hour)
	lpLatch(s, openaiOwner, types.LLMLimitUsage, regainAt)

	conn := watchdogClaw(t, s, multi)
	cc := lpLiveConn(t, s, multi)
	if limitedUntil(t, s, multi) != 0 || lpGateBlocked(cc) {
		t.Fatal("claw on its anthropic key was parked by the openai limit before any heartbeat")
	}

	lkSendHeartbeat(t, s, conn, multi, "openai")
	lkAssertLimitKey(t, s, multi, lpOpenAIKey, false)
	if got := limitedUntil(t, s, multi); got != regainAt.UnixMilli() {
		t.Fatalf("claw on openai limited until %d, want %d", got, regainAt.UnixMilli())
	}
	if !lpGateBlocked(cc) {
		t.Fatal("claw running on the limited openai key accepts delivery")
	}

	insertPendingMessage(t, s.db, multi, "lk-queued-while-parked", now())
	lkSendHeartbeat(t, s, conn, multi, "anthropic")
	lkAssertLimitKey(t, s, multi, "", true)
	if limitedUntil(t, s, multi) != 0 || lpGateBlocked(cc) {
		t.Fatal("moving back onto anthropic left the claw parked")
	}
	if got := readTestHubMessage(t, conn).Content; got != "lk-queued-while-parked" {
		t.Fatalf("delivered %q after the unpark, want the queued message", got)
	}

	lkSendHeartbeat(t, s, conn, multi, "OpenAI")
	lkAssertLimitKey(t, s, multi, lpOpenAIKey, false)
	if !lpGateBlocked(cc) || limitedUntil(t, s, multi) != regainAt.UnixMilli() {
		t.Fatal("a mixed-case openai heartbeat did not park the claw")
	}

	for _, forged := range []string{"fireworks", "<script>", strings.Repeat("a", 10*1024)} {
		lkSendHeartbeat(t, s, conn, multi, forged)
		lkAssertLimitKey(t, s, multi, lpOpenAIKey, false)
		if !lpGateBlocked(cc) || limitedUntil(t, s, multi) != regainAt.UnixMilli() {
			t.Fatalf("heartbeat provider %.20q changed the park", forged)
		}
	}
	// A rejected provider does not stick: openai again is still openai.
	lkSendHeartbeat(t, s, conn, multi, "anthropic")
	lkAssertLimitKey(t, s, multi, "", true)
	if lpGateBlocked(cc) {
		t.Fatal("anthropic after rejected providers left the claw parked")
	}
}

// T-B5.2 (NFR9): a steady session writes limit_key once; repeated, rejected
// and reconnect-repeated reports of the same provider issue no UPDATE.
func TestLimitKeyFollowsHeartbeatProviderWritesOnlyOnChange(t *testing.T) {
	s := lpServer(t, nil)
	const multi = "lk-claw-steady"
	lpInsertClaw(t, s, multi, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")
	if _, err := s.db.Exec(`CREATE TABLE lk_limit_key_updates(claw_id TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER lk_count_limit_key AFTER UPDATE OF limit_key ON claws BEGIN INSERT INTO lk_limit_key_updates VALUES(NEW.id); END`); err != nil {
		t.Fatal(err)
	}
	updates := func() int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM lk_limit_key_updates WHERE claw_id=?`, multi).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	conn := watchdogClaw(t, s, multi)
	lkSendHeartbeat(t, s, conn, multi, "anthropic")
	if n := updates(); n != 0 {
		t.Fatalf("heartbeat on the claw's own provider wrote limit_key %d times, want 0", n)
	}
	lkSendHeartbeat(t, s, conn, multi, "openai")
	lkAssertLimitKey(t, s, multi, lpOpenAIKey, false)
	for _, provider := range []string{"openai", "openai", "fireworks", "openai"} {
		lkSendHeartbeat(t, s, conn, multi, provider)
	}
	if n := updates(); n != 1 {
		t.Fatalf("limit_key written %d times for one provider change, want 1", n)
	}

	// A reconnect starts with an empty cache; the stored key already matches.
	_ = conn.Close(websocket.StatusNormalClosure, "reconnect")
	conn2 := watchdogClaw(t, s, multi)
	lkSendHeartbeat(t, s, conn2, multi, "openai")
	if n := updates(); n != 1 {
		t.Fatalf("limit_key written %d times after a reconnect on the same provider, want 1", n)
	}
	lkAssertLimitKey(t, s, multi, lpOpenAIKey, false)
}

// T-B5.4: park, release, reconcile and the registration seed all read a
// claw's key as COALESCE(limit_key, llm_key).
func TestEffectiveLimitKeySQL(t *testing.T) {
	s := lpServer(t, nil)
	const (
		onOpenAI    = "lk-anthropic-key-on-openai"
		onAnthropic = "lk-anthropic-key-on-anthropic"
		openaiOwn   = "lk-openai-key-on-openai"
		openaiMoved = "lk-openai-key-on-anthropic"
	)
	lpInsertClaw(t, s, onOpenAI, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")
	lpInsertClaw(t, s, onAnthropic, lpAnthropicKey, `["anthropic","openai"]`, "anthropic/claude-sonnet-4-6", "")
	lpInsertClaw(t, s, openaiOwn, lpOpenAIKey, `["openai","anthropic"]`, "openai/gpt-5.5", "")
	lpInsertClaw(t, s, openaiMoved, lpOpenAIKey, `["openai","anthropic"]`, "openai/gpt-5.5", "")
	conns := map[string]*clawConn{}
	for _, id := range []string{onOpenAI, onAnthropic, openaiOwn, openaiMoved} {
		conns[id] = lpBusyConn(s, id)
	}
	if !s.setClawLimitProvider(conns[onOpenAI], onOpenAI, "openai") || !s.setClawLimitProvider(conns[openaiMoved], openaiMoved, "anthropic") {
		t.Fatal("setClawLimitProvider rejected a provider in the claw's set")
	}
	lkAssertLimitKey(t, s, openaiMoved, lpAnthropicKey, false)

	assertParked := func(label string, want map[string]bool) {
		t.Helper()
		for id, wantParked := range want {
			if parked := limitedUntil(t, s, id) != 0; parked != wantParked {
				t.Errorf("%s: claw %s parked=%v, want %v", label, id, parked, wantParked)
			}
			if blocked := lpGateBlocked(conns[id]); blocked != wantParked {
				t.Errorf("%s: claw %s gate blocked=%v, want %v", label, id, blocked, wantParked)
			}
		}
	}

	if got, want := s.clawsForLLMKey(lpOpenAIKey), []string{onOpenAI, openaiOwn}; !reflect.DeepEqual(sortedCopy(got), want) {
		t.Fatalf("clawsForLLMKey(openai) = %v, want %v", got, want)
	}
	if keyID, provider := s.resolveClawLLMKey(onOpenAI); keyID != lpOpenAIKey || provider != "openai" {
		t.Fatalf("resolveClawLLMKey(on openai) = (%q, %q), want the openai key", keyID, provider)
	}

	// The claw discovering the limit while on openai records it on the openai key.
	openaiAt := lpRegainAt(time.Hour)
	s.handleLLMUsageLimit(conns[onOpenAI], onOpenAI, types.LLMUsageLimit{Reason: types.LLMLimitUsage, RegainAt: openaiAt, Message: lpProviderMessage})
	if record, ok := s.loadLLMUsageLimit(lpOpenAIKey); !ok || !record.Active() {
		t.Fatal("limit discovered on openai was not recorded under the openai key")
	}
	if _, ok := s.loadLLMUsageLimit(lpAnthropicKey); ok {
		t.Fatal("limit discovered on openai was recorded under the claw's anthropic llm_key")
	}
	assertParked("openai limit", map[string]bool{onOpenAI: true, openaiOwn: true, onAnthropic: false, openaiMoved: false})

	anthropicAt := lpRegainAt(3 * time.Hour)
	s.handleLLMUsageLimit(conns[onAnthropic], onAnthropic, types.LLMUsageLimit{Reason: types.LLMLimitCredit, RegainAt: anthropicAt, Message: lpProviderMessage})
	assertParked("both limits", map[string]bool{onOpenAI: true, openaiOwn: true, onAnthropic: true, openaiMoved: true})
	if got := limitedUntil(t, s, openaiMoved); got != anthropicAt.UnixMilli() {
		t.Fatalf("openai-key claw on anthropic limited until %d, want the anthropic deadline %d", got, anthropicAt.UnixMilli())
	}

	s.releaseLLMUsageLimit(lpOpenAIKey, "test release", false)
	assertParked("openai released", map[string]bool{onOpenAI: false, openaiOwn: false, onAnthropic: true, openaiMoved: true})

	// Reconcile: a stale block on a claw whose effective key has no active
	// record is cleared; a claw parked by its effective key's live record is
	// spared even though its own llm_key has none.
	if _, err := s.db.Exec(`UPDATE claws SET llm_limited_until=? WHERE id=?`, openaiAt.UnixMilli(), onOpenAI); err != nil {
		t.Fatal(err)
	}
	s.reconcileLLMUsageLimitLatches()
	if got := limitedUntil(t, s, onOpenAI); got != 0 {
		t.Errorf("reconcile kept a stale openai block (until %d) on a claw whose openai key is released", got)
	}
	if got := limitedUntil(t, s, openaiMoved); got != anthropicAt.UnixMilli() {
		t.Errorf("reconcile cleared the live anthropic block of the openai-key claw on anthropic (until %d)", got)
	}

	// Registration after a restart seeds from the effective key's record.
	fresh := &clawConn{id: openaiMoved, tenantID: "test-tenant-id", awaitingResponse: true}
	if _, err := s.db.Exec(`UPDATE claws SET llm_limited_until=0 WHERE id=?`, openaiMoved); err != nil {
		t.Fatal(err)
	}
	s.seedLLMLimitForConnection(fresh, openaiMoved)
	if got := limitedUntil(t, s, openaiMoved); got != anthropicAt.UnixMilli() || !lpGateBlocked(fresh) {
		t.Fatalf("registration seed left the claw on the limited anthropic key unparked (until %d)", got)
	}
	freshOpenAI := &clawConn{id: onOpenAI, tenantID: "test-tenant-id", awaitingResponse: true}
	s.seedLLMLimitForConnection(freshOpenAI, onOpenAI)
	if limitedUntil(t, s, onOpenAI) != 0 || lpGateBlocked(freshOpenAI) {
		t.Fatal("registration seed parked a claw on openai by its anthropic llm_key's limit")
	}
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// T-B5.6: Stage A drift (stored initial provider openai, llm_key an anthropic
// key) parks by the provider the heartbeat reports, the same key its
// limited_providers entries are resolved from.
func TestDriftedClawParksByCurrentProvider(t *testing.T) {
	s := lpServer(t, nil)
	const (
		drifted       = "lk-drift-two-providers"
		driftedOpenAI = "lk-drift-openai-only"
		anthropicOwn  = "lk-drift-anthropic-owner"
		openaiOwner   = "lk-drift-openai-owner"
	)
	lpInsertClaw(t, s, drifted, lpAnthropicKey, `["openai","anthropic"]`, "openai/gpt-5.5", "")
	lpInsertClaw(t, s, driftedOpenAI, lpAnthropicKey, `["openai"]`, "openai/gpt-5.5", "")
	lpInsertClaw(t, s, anthropicOwn, lpAnthropicKey, `["anthropic"]`, "anthropic/claude-sonnet-4-6", "")
	lpInsertClaw(t, s, openaiOwner, lpOpenAIKey, `["openai"]`, "openai/gpt-5.5", "")
	cc := lpBusyConn(s, drifted)
	ccOpenAI := lpBusyConn(s, driftedOpenAI)

	s.observeHeartbeatModelProvider(cc, drifted, "anthropic")
	lkAssertLimitKey(t, s, drifted, "", true)
	s.observeHeartbeatModelProvider(ccOpenAI, driftedOpenAI, "openai")
	lkAssertLimitKey(t, s, driftedOpenAI, lpOpenAIKey, false)

	anthropicAt := lpRegainAt(time.Hour)
	lpLatch(s, anthropicOwn, types.LLMLimitUsage, anthropicAt)
	if got := limitedUntil(t, s, drifted); got != anthropicAt.UnixMilli() || !lpGateBlocked(cc) {
		t.Fatalf("drifted claw on anthropic not parked by the anthropic limit (until %d)", got)
	}
	if limitedUntil(t, s, driftedOpenAI) != 0 || lpGateBlocked(ccOpenAI) {
		t.Fatal("drifted claw running on openai was parked by its anthropic llm_key's limit")
	}
	lpAssertEntries(t, "drifted on anthropic", lpDetail(t, s, drifted).LimitedProviders,
		[]types.ClawLimitedProvider{lpEntry("anthropic", anthropicAt, types.LLMLimitUsage, true)})
	if got := lpDetail(t, s, driftedOpenAI).LimitedProviders; got != nil {
		t.Fatalf("anthropic limit surfaced on the drifted openai-only claw: %s", lpJSON(got))
	}

	openaiAt := lpRegainAt(2 * time.Hour)
	lpLatch(s, openaiOwner, types.LLMLimitCredit, openaiAt)
	if got := limitedUntil(t, s, driftedOpenAI); got != openaiAt.UnixMilli() || !lpGateBlocked(ccOpenAI) {
		t.Fatalf("drifted claw on openai not parked by the openai limit (until %d)", got)
	}
	lpAssertEntries(t, "drifted on openai", lpDetail(t, s, driftedOpenAI).LimitedProviders,
		[]types.ClawLimitedProvider{lpEntry("openai", openaiAt, types.LLMLimitCredit, true)})

	// The two-provider drifted claw moves onto openai: off the anthropic park,
	// onto the openai one.
	s.observeHeartbeatModelProvider(cc, drifted, "openai")
	lkAssertLimitKey(t, s, drifted, lpOpenAIKey, false)
	if got := limitedUntil(t, s, drifted); got != openaiAt.UnixMilli() {
		t.Fatalf("drifted claw moved onto openai limited until %d, want the openai deadline %d", got, openaiAt.UnixMilli())
	}

	s.releaseLLMUsageLimit(lpAnthropicKey, "test release", false)
	if limitedUntil(t, s, drifted) == 0 || limitedUntil(t, s, driftedOpenAI) == 0 {
		t.Fatal("releasing the anthropic key unparked a drifted claw running on openai")
	}
	s.releaseLLMUsageLimit(lpOpenAIKey, "test release", false)
	for _, id := range []string{drifted, driftedOpenAI} {
		if limitedUntil(t, s, id) != 0 {
			t.Fatalf("releasing the openai key left drifted claw %s parked", id)
		}
	}
	if lpGateBlocked(cc) || lpGateBlocked(ccOpenAI) {
		t.Fatal("released drifted claws still block delivery")
	}
}
