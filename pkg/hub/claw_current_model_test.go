package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

const ccmDefaultModel = "anthropic/claude-sonnet-4-6"

func ccmInsertClaw(t *testing.T, s *Server, id, status, defaultModel, applied, fallback string) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO claws(id, tenant_id, name, status, llm_key, llm_providers, default_model, applied_model, model_fallback, tags, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,datetime('now'))`,
		id, "test-tenant-id", id, status, lpAnthropicKey, `["anthropic","openai"]`, defaultModel, applied, fallback, "[]"); err != nil {
		t.Fatalf("insert claw %s: %v", id, err)
	}
	// A delivered message keeps registration from queuing a wake turn.
	if _, err := s.db.Exec(`INSERT INTO messages(id,claw_id,tenant_id,role,content,format,created_at,delivered_at) VALUES(?,?,?,?,?,?,?,?)`,
		"seed-"+id, id, "test-tenant-id", "system", "seed", "pre", time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("seed message for %s: %v", id, err)
	}
}

// ccmAssertNoKeyLeak fails when a claw payload names or carries a key.
func ccmAssertNoKeyLeak(t *testing.T, body []byte) {
	t.Helper()
	for _, secret := range []string{lpAnthropicKey, lpOpenAIKey, lpAnthropicSecret, lpOpenAISecret, "key_id", "llm_key"} {
		if strings.Contains(string(body), secret) {
			t.Errorf("claw payload leaks %q: %s", secret, body)
		}
	}
}

// ccmViews returns the claw's list and detail payloads as raw JSON objects.
func ccmViews(t *testing.T, s *Server, clawID string) map[string]map[string]json.RawMessage {
	t.Helper()
	listRec := lpServe(t, s, http.MethodGet, "/api/claws", "")
	ccmAssertNoKeyLeak(t, listRec.Body.Bytes())
	views := map[string]map[string]json.RawMessage{}
	for _, c := range lpDecode[[]map[string]json.RawMessage](t, listRec) {
		var id string
		_ = json.Unmarshal(c["id"], &id)
		if id == clawID {
			views["list"] = c
		}
	}
	if views["list"] == nil {
		t.Fatalf("claw %s missing from GET /api/claws: %s", clawID, listRec.Body.String())
	}
	detailRec := lpServe(t, s, http.MethodGet, "/api/claws/"+clawID, "")
	ccmAssertNoKeyLeak(t, detailRec.Body.Bytes())
	views["detail"] = lpDecode[map[string]json.RawMessage](t, detailRec)
	return views
}

func ccmCurrentModel(t *testing.T, view map[string]json.RawMessage) (string, bool) {
	t.Helper()
	raw, ok := view["current_model"]
	if !ok {
		return "", false
	}
	var model string
	if err := json.Unmarshal(raw, &model); err != nil {
		t.Fatalf("current_model %s: %v", raw, err)
	}
	return model, true
}

func ccmAssertCurrentModel(t *testing.T, s *Server, clawID, want string) {
	t.Helper()
	for name, view := range ccmViews(t, s, clawID) {
		got, ok := ccmCurrentModel(t, view)
		if want == "" {
			if ok {
				t.Errorf("%s %s: current_model = %q, want absent", name, clawID, got)
			}
			continue
		}
		if got != want {
			t.Errorf("%s %s: current_model = %q (present=%v), want %q", name, clawID, got, ok, want)
		}
	}
}

// T-B6.3: current_model and model_fallback of offline claws, in the list and
// the detail; key ids and names never appear; an unreadable model_fallback is
// absent and does not drop the claw.
func TestClawCurrentModelAndFallback(t *testing.T) {
	s := lpServer(t, nil)
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	withStage := `{"requested":"openai/gpt-5.5","reason":"unknown_model","stage_id":"implement","at":"2026-12-14T10:00:00Z"}`
	withoutStage := `{"requested":"openai/gpt-5.5","reason":"claw_unreachable","at":"2026-12-14T10:00:00Z"}`
	cases := []struct {
		id, defaultModel, applied, fallback string
		wantModel                           string
		wantFallback                        *types.ClawModelFallback
		wantKeys                            []string
	}{
		{id: "ccm-never-switched", defaultModel: ccmDefaultModel, wantModel: ccmDefaultModel},
		{id: "ccm-on-stage-model", defaultModel: ccmDefaultModel, applied: "openai/gpt-5.5", wantModel: "openai/gpt-5.5"},
		{id: "ccm-reset-to-default", defaultModel: ccmDefaultModel, applied: stageModelDefault, wantModel: ccmDefaultModel},
		{id: "ccm-no-default-model", applied: stageModelDefault},
		{id: "ccm-fallback-stage", defaultModel: ccmDefaultModel, applied: stageModelDefault, fallback: withStage, wantModel: ccmDefaultModel,
			wantFallback: &types.ClawModelFallback{Requested: "openai/gpt-5.5", Reason: "unknown_model", StageID: "implement", At: at},
			wantKeys:     []string{"at", "reason", "requested", "stage_id"}},
		{id: "ccm-fallback-no-stage", defaultModel: ccmDefaultModel, applied: stageModelDefault, fallback: withoutStage, wantModel: ccmDefaultModel,
			wantFallback: &types.ClawModelFallback{Requested: "openai/gpt-5.5", Reason: "claw_unreachable", At: at},
			wantKeys:     []string{"at", "reason", "requested"}},
		{id: "ccm-fallback-unreadable", defaultModel: ccmDefaultModel, applied: stageModelDefault, fallback: `{"requested":`, wantModel: ccmDefaultModel},
		{id: "ccm-fallback-wrong-shape", defaultModel: ccmDefaultModel, applied: "openai/gpt-5.5", fallback: `["openai/gpt-5.5"]`, wantModel: "openai/gpt-5.5"},
	}
	for _, tc := range cases {
		ccmInsertClaw(t, s, tc.id, "offline", tc.defaultModel, tc.applied, tc.fallback)
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			ccmAssertCurrentModel(t, s, tc.id, tc.wantModel)
			for name, view := range ccmViews(t, s, tc.id) {
				raw, present := view["model_fallback"]
				if tc.wantFallback == nil {
					if present {
						t.Errorf("%s: model_fallback = %s, want absent", name, raw)
					}
					continue
				}
				if !present {
					t.Fatalf("%s: model_fallback absent, want %+v", name, *tc.wantFallback)
				}
				var got types.ClawModelFallback
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatalf("%s: model_fallback %s: %v", name, raw, err)
				}
				if got.Requested != tc.wantFallback.Requested || got.Reason != tc.wantFallback.Reason || got.StageID != tc.wantFallback.StageID || !got.At.Equal(tc.wantFallback.At) {
					t.Errorf("%s: model_fallback = %+v, want %+v", name, got, *tc.wantFallback)
				}
				var keys map[string]json.RawMessage
				if err := json.Unmarshal(raw, &keys); err != nil {
					t.Fatal(err)
				}
				if len(keys) != len(tc.wantKeys) {
					t.Errorf("%s: model_fallback keys = %s, want %v", name, raw, tc.wantKeys)
				}
				for _, k := range tc.wantKeys {
					if _, ok := keys[k]; !ok {
						t.Errorf("%s: model_fallback %s lacks %q", name, raw, k)
					}
				}
			}
		})
	}

	// Clearing claws.model_fallback (the next successful switch writes '')
	// removes it from both views.
	if _, err := s.db.Exec(`UPDATE claws SET model_fallback='', applied_model='openai/gpt-5.5' WHERE id='ccm-fallback-stage'`); err != nil {
		t.Fatal(err)
	}
	for name, view := range ccmViews(t, s, "ccm-fallback-stage") {
		if raw, ok := view["model_fallback"]; ok {
			t.Errorf("%s: model_fallback after clear = %s, want absent", name, raw)
		}
	}
	ccmAssertCurrentModel(t, s, "ccm-fallback-stage", "openai/gpt-5.5")
}

// ccmHeartbeat writes one heartbeat and returns once the hub processed it:
// last_seen is written after the in-memory heartbeat state.
func ccmHeartbeat(t *testing.T, s *Server, conn *websocket.Conn, clawID string, payload map[string]any) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE claws SET last_seen=NULL WHERE id=?`, clawID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	payload["gateway_healthy"] = true
	if err := wsjson.Write(ctx, conn, types.WSMessage{Type: "heartbeat", Payload: payload}); err != nil {
		t.Fatalf("write heartbeat: %v", err)
	}
	eventuallyWatchdog(t, func() bool {
		var seen sql.NullString
		_ = s.db.QueryRow(`SELECT last_seen FROM claws WHERE id=?`, clawID).Scan(&seen)
		return seen.Valid
	}, "heartbeat processed")
}

// T-B6.3: while connected, current_model is the last plausible heartbeat
// model (provider-qualified); heartbeats without a model or with an
// implausible one keep it; once the connection is gone it falls back to the
// stored session model. Run with -race: detail reads race the heartbeats.
func TestClawCurrentModelFollowsHeartbeat(t *testing.T) {
	s := lpServer(t, nil)
	const claw = "ccm-live"
	ccmInsertClaw(t, s, claw, "starting", ccmDefaultModel, stageModelDefault, "")
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	conn := connectTestClaw(t, s, ts, claw)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = conn.Close(websocket.StatusNormalClosure, "done")
		}
	})
	// Drain hub frames so the hub never blocks writing to this claw.
	go func() {
		for {
			var msg types.WSMessage
			if err := wsjson.Read(context.Background(), conn, &msg); err != nil {
				return
			}
		}
	}()

	ccmAssertCurrentModel(t, s, claw, ccmDefaultModel)

	// Concurrent readers of the claw while heartbeats update the cache.
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 2 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				req := httptest.NewRequest(http.MethodGet, "/api/claws/"+claw, nil)
				req = req.WithContext(context.WithValue(req.Context(), ctxTenantKey{}, "test-tenant-id"))
				req.SetPathValue("id", claw)
				s.handleClawDetail(httptest.NewRecorder(), req)
				// A reader that never yields starves the heartbeat writer on a
				// single CPU (GOMAXPROCS=1), so its write times out.
				time.Sleep(time.Millisecond)
			}
		}()
	}

	ccmHeartbeat(t, s, conn, claw, map[string]any{"model": "gpt-5.5", "model_provider": "openai"})
	ccmHeartbeat(t, s, conn, claw, map[string]any{"model": "gpt-5.5", "model_provider": "openai", "context_usage": 10})
	close(stop)
	readers.Wait()
	ccmAssertCurrentModel(t, s, claw, "openai/gpt-5.5")

	ccmHeartbeat(t, s, conn, claw, map[string]any{"model": "anthropic/claude-opus-4-6", "model_provider": "anthropic"})
	ccmAssertCurrentModel(t, s, claw, "anthropic/claude-opus-4-6")

	ccmHeartbeat(t, s, conn, claw, map[string]any{})
	ccmAssertCurrentModel(t, s, claw, "anthropic/claude-opus-4-6")

	ccmHeartbeat(t, s, conn, claw, map[string]any{"model": "<script>alert(1)</script>", "model_provider": "openai"})
	ccmAssertCurrentModel(t, s, claw, "anthropic/claude-opus-4-6")

	_ = conn.Close(websocket.StatusNormalClosure, "done")
	closed = true
	eventuallyWatchdog(t, func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		_, ok := s.claws[claw]
		return !ok
	}, "claw connection removed")
	ccmAssertCurrentModel(t, s, claw, ccmDefaultModel)
}

// T-B6.3 "no deadlock": hub code holds a claw's mutex across DB calls
// (requestCheckpoint inserts its row under cc.mu). GET /api/claws must not
// wait for that mutex while its cursor holds the test server's only DB
// connection, or the two block each other forever.
func TestClawListCurrentModelDoesNotHoldCursorAcrossClawLock(t *testing.T) {
	s := lpServer(t, nil)
	const claw = "ccm-locked"
	ccmInsertClaw(t, s, claw, "starting", ccmDefaultModel, stageModelDefault, "")
	cc := &clawConn{id: claw, tenantID: "test-tenant-id", heartbeatModel: "openai/gpt-5.5"}
	s.mu.Lock()
	s.claws[claw] = cc
	s.mu.Unlock()
	t.Cleanup(func() {
		s.mu.Lock()
		delete(s.claws, claw)
		s.mu.Unlock()
	})

	// Same order as requestCheckpoint: the claw mutex first, then the DB.
	cc.mu.Lock()
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			cc.mu.Unlock()
		}
	}
	defer unlock()
	rec := httptest.NewRecorder()
	listed := make(chan struct{})
	go func() {
		defer close(listed)
		req := httptest.NewRequest(http.MethodGet, "/api/claws", nil)
		req = req.WithContext(context.WithValue(req.Context(), ctxTenantKey{}, "test-tenant-id"))
		s.handleClaws(rec, req)
	}()
	// Let the list reach the claw row (it then waits for cc.mu either way).
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := s.db.ExecContext(ctx, `UPDATE claws SET last_seen=? WHERE id=?`, now(), claw)
	unlock()
	<-listed
	if err != nil {
		t.Fatalf("a DB write under the claw mutex blocked behind GET /api/claws (%v): the list waits for cc.mu while its cursor holds the only connection", err)
	}
	var out []types.Claw
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out) != 1 || out[0].CurrentModel != "openai/gpt-5.5" {
		t.Fatalf("GET /api/claws = %d %s, want the claw with current_model openai/gpt-5.5", rec.Code, rec.Body.String())
	}
}
