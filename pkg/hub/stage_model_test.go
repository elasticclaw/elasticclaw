package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

// Fixtures for the Stage B session model tests (04 §9). Every key is fake.
const (
	smAnthropicKey = "sm-anthropic"
	smOpenAIKey    = "sm-openai"
	smGrokKey      = "sm-grok"
	smOpenAIModel  = "openai/gpt-5.5"
	smHaikuModel   = "anthropic/claude-haiku-4-5"
	smDefaultModel = "anthropic/claude-sonnet-4-6"
	smStage        = "research"
)

func smKeys() types.LLMKeysList {
	return types.LLMKeysList{
		{Name: smAnthropicKey, Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
		{Name: smOpenAIKey, Provider: "openai", APIKey: "sk-test-openai"},
		{Name: smGrokKey, Provider: "grok", APIKey: "sk-test-grok"},
	}
}

// smServer is a hub with the standard keys (or cfg) and a live HTTP server for
// fake bridges.
func smServer(t *testing.T, cfg *types.HubConfig) (*Server, *httptest.Server) {
	t.Helper()
	if cfg == nil {
		cfg = &types.HubConfig{LLMKeys: smKeys()}
	}
	cfg.ClawToken = "claw-token"
	s, _ := NewTestServerWithConfig(t, cfg, "", "", "")
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

// smClawOpts describes a claw row. Zero values mean the standard claw of 04
// §4: Anthropic initial, providers anthropic+openai, stage_models
// [haiku, gpt-5.5], in stage "research". "NULL" stores SQL NULL.
type smClawOpts struct {
	LLMKey      string
	Providers   string
	StageModels string
	Stage       string
	Tags        string
	Desired     string
	Gen         int64
	Applied     string
	LimitKey    string
	NoTaskRun   bool
}

func smInsertClaw(t *testing.T, s *Server, id string, o smClawOpts) {
	t.Helper()
	if o.LLMKey == "" {
		o.LLMKey = smAnthropicKey
	}
	if o.Providers == "" {
		o.Providers = `["anthropic","openai"]`
	}
	if o.StageModels == "" {
		o.StageModels = `["` + smHaikuModel + `","` + smOpenAIModel + `"]`
	}
	if o.Stage == "" {
		o.Stage = smStage
	}
	if o.Tags == "" {
		o.Tags = "[]"
	}
	nullable := func(v string) any {
		if v == "NULL" {
			return nil
		}
		return v
	}
	var limitKey any
	if o.LimitKey != "" {
		limitKey = o.LimitKey
	}
	if _, err := s.db.Exec(`INSERT INTO claws(id, tenant_id, name, template, status, llm_key, llm_providers, stage_models,
		default_model, pipeline_stage, tags, desired_model, desired_model_generation, applied_model, limit_key, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, "test-tenant-id", id, "elasticclaw", "starting", o.LLMKey, nullable(o.Providers), nullable(o.StageModels),
		smDefaultModel, o.Stage, o.Tags, o.Desired, o.Gen, o.Applied, limitKey, now()); err != nil {
		t.Fatalf("insert claw %s: %v", id, err)
	}
	// An already-delivered row keeps registration from queuing a wake turn
	// (same reason as watchdogClaw).
	if _, err := s.db.Exec(`INSERT INTO messages(id,claw_id,tenant_id,role,content,format,created_at,delivered_at) VALUES(?,?,?,?,?,?,?,?)`,
		"seed-"+id, id, "test-tenant-id", "system", "seed", "pre", time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("seed message for %s: %v", id, err)
	}
	if !o.NoTaskRun {
		if _, _, err := s.ensureTaskRunForClaw(id, TaskRunStart{RunKind: taskRunKindPRTask, OwnerType: taskRunOwnerFactory, AnalyticsEnabled: true, RequiresPR: true}); err != nil {
			t.Fatalf("ensure task run for %s: %v", id, err)
		}
	}
}

func smSetModelState(t *testing.T, s *Server, id, desired string, gen int64, applied string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE claws SET desired_model=?, desired_model_generation=?, applied_model=? WHERE id=?`, desired, gen, applied, id); err != nil {
		t.Fatal(err)
	}
}

func smQueueMessage(t *testing.T, s *Server, clawID, msgID, content string) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO messages(id,claw_id,tenant_id,role,content,format,created_at,delivered_at) VALUES(?,?,?,?,?,?,?,NULL)`,
		msgID, clawID, "test-tenant-id", "user", content, "", now()); err != nil {
		t.Fatal(err)
	}
}

type smRowState struct {
	Desired, Applied, Fallback string
	Gen                        int64
	LimitKey                   sql.NullString
	LimitedUntil               int64
}

func smRow(t *testing.T, s *Server, id string) smRowState {
	t.Helper()
	var r smRowState
	if err := s.db.QueryRow(`SELECT desired_model, desired_model_generation, applied_model, model_fallback, limit_key, COALESCE(llm_limited_until,0) FROM claws WHERE id=?`, id).
		Scan(&r.Desired, &r.Gen, &r.Applied, &r.Fallback, &r.LimitKey, &r.LimitedUntil); err != nil {
		t.Fatalf("read claw %s: %v", id, err)
	}
	return r
}

// smEvent is one model_selected row: its detail and source column.
type smEvent struct {
	Detail map[string]any
	Source string
	Raw    string
}

func (e smEvent) str(key string) string {
	v, _ := e.Detail[key].(string)
	return v
}

func (e smEvent) gen() int64 {
	v, _ := e.Detail["generation"].(json.Number)
	n, _ := v.Int64()
	return n
}

func smEvents(t *testing.T, s *Server, clawID string) []smEvent {
	t.Helper()
	rows, err := s.db.Query(`SELECT e.detail, e.source FROM task_run_events e JOIN claws c ON c.task_run_id=e.run_id
		WHERE c.id=? AND e.event_type=? ORDER BY e.rowid`, clawID, taskRunEventModelSelected)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	defer rows.Close()
	var out []smEvent
	for rows.Next() {
		var raw, source string
		if err := rows.Scan(&raw, &source); err != nil {
			t.Fatal(err)
		}
		ev := smEvent{Source: source, Raw: raw}
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&ev.Detail); err != nil {
			t.Fatalf("event detail %q: %v", raw, err)
		}
		out = append(out, ev)
	}
	return out
}

func smEventsWithStatus(t *testing.T, s *Server, clawID, status string) []smEvent {
	t.Helper()
	var out []smEvent
	for _, ev := range smEvents(t, s, clawID) {
		if ev.str("status") == status {
			out = append(out, ev)
		}
	}
	return out
}

func smWaitEvents(t *testing.T, s *Server, clawID string, n int) []smEvent {
	t.Helper()
	var evs []smEvent
	smEventually(t, func() bool {
		evs = smEvents(t, s, clawID)
		return len(evs) >= n
	}, fmt.Sprintf("%d model_selected events", n))
	return evs
}

func smNotices(t *testing.T, s *Server, clawID string) []string {
	t.Helper()
	return hubNotices(t, s, clawID, "%⚠%")
}

func smFallbackNotice(stage, model, reason string) string {
	return fmt.Sprintf("[hub] ⚠ Stage %q: model %q could not be used (%s); continuing on the default model.", stage, model, reason)
}

func smEventually(t *testing.T, check func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func smInsertLimitRecord(t *testing.T, s *Server, keyID string, retryAt time.Time, released bool) {
	t.Helper()
	var releasedAt int64
	if released {
		releasedAt = time.Now().Add(-time.Minute).UnixMilli()
	}
	if _, err := s.db.Exec(`INSERT INTO llm_usage_limits(key_id, provider, reason, message, regain_at, retry_at, retries, detected_at, detected_claw_id, released_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, keyID, "openai", types.LLMLimitUsage, "usage limit", 0, retryAt.UnixMilli(), 0, time.Now().Add(-time.Hour).UnixMilli(), "", releasedAt); err != nil {
		t.Fatal(err)
	}
}

// smLog captures the standard logger (thread-safe; restored at cleanup).
type smLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *smLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *smLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *smLog) count(substr string) int { return strings.Count(l.String(), substr) }

func smCaptureLog(t *testing.T) *smLog {
	t.Helper()
	l := &smLog{}
	prev := log.Writer()
	log.SetOutput(l)
	t.Cleanup(func() { log.SetOutput(prev) })
	return l
}

func smWaitLog(t *testing.T, l *smLog, substr string, n int) {
	t.Helper()
	smEventually(t, func() bool { return l.count(substr) >= n }, fmt.Sprintf("log %q x%d", substr, n))
}

const smDropLog = "session model report dropped"

// ---- fake bridge (04 §9.1) ----

type smFrame struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// smReply answers one session_model request; nil withholds the ack.
type smReply func(p types.SessionModelPayload) *types.SessionModelAck

type smBridge struct {
	t      *testing.T
	s      *Server
	clawID string
	conn   *websocket.Conn
	done   chan struct{}

	mu       sync.Mutex
	frames   []smFrame
	reply    smReply
	observer func(p types.SessionModelPayload)
}

// smConnect registers a fake bridge, with or without session.model, and
// answers session_model frames with reply (nil: never). gateway_ready is false
// so registration starts no wake turn or bootstrap checkpoint.
func smConnect(t *testing.T, s *Server, ts *httptest.Server, clawID string, capable bool, reply smReply) *smBridge {
	t.Helper()
	b := &smBridge{t: t, s: s, clawID: clawID, reply: reply, done: make(chan struct{})}
	b.dial(ts, capable)
	return b
}

func (b *smBridge) dial(ts *httptest.Server, capable bool) {
	t := b.t
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/claw/ws", nil)
	if err != nil {
		t.Fatalf("dial claw websocket: %v", err)
	}
	conn.SetReadLimit(1 << 22)
	ready := false
	var caps []string
	if capable {
		caps = []string{types.CapabilitySessionModel}
	}
	if err := wsjson.Write(ctx, conn, types.WSMessage{Type: "register", Payload: types.RegisterPayload{
		ClawID: b.clawID, Name: b.clawID, Template: "elasticclaw", Token: "claw-token", GatewayReady: &ready, Capabilities: caps,
	}}); err != nil {
		t.Fatalf("register claw: %v", err)
	}
	var ack types.WSMessage
	if err := wsjson.Read(ctx, conn, &ack); err != nil || ack.Type != "registered" {
		t.Fatalf("read registration ack: type=%q err=%v", ack.Type, err)
	}
	b.conn = conn
	go b.readLoop()
	t.Cleanup(func() { b.close() })
	b.awaitRegistered()
}

// awaitRegistered returns once the hub has finished its registration sequence
// and entered the connection's read loop. The hub writes "registered" before
// it reads the stored session model for the register re-send and drains the
// queue, so a test that changes the claw row right after the ack would race
// that read. A ping is answered only while the hub reads the socket, which it
// first does in the read loop; the fake bridge's readLoop must already run to
// receive the pong.
func (b *smBridge) awaitRegistered() {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.conn.Ping(ctx); err != nil {
		b.t.Fatalf("await registration of %s: %v", b.clawID, err)
	}
}

func (b *smBridge) close() {
	_ = b.conn.Close(websocket.StatusNormalClosure, "done")
	<-b.done
}

func (b *smBridge) readLoop() {
	defer close(b.done)
	for {
		var f smFrame
		if err := wsjson.Read(context.Background(), b.conn, &f); err != nil {
			return
		}
		b.mu.Lock()
		b.frames = append(b.frames, f)
		reply, observer := b.reply, b.observer
		b.mu.Unlock()
		if f.Type != "session_model" {
			continue
		}
		var p types.SessionModelPayload
		if err := json.Unmarshal(f.Payload, &p); err != nil {
			b.t.Errorf("decode session_model: %v", err)
			continue
		}
		if observer != nil {
			observer(p)
		}
		if reply == nil {
			continue
		}
		if ack := reply(p); ack != nil {
			_ = b.write("session_model_ack", ack)
		}
	}
}

func (b *smBridge) setReply(r smReply) {
	b.mu.Lock()
	b.reply = r
	b.mu.Unlock()
}

func (b *smBridge) write(typ string, payload any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return wsjson.Write(ctx, b.conn, types.WSMessage{Type: typ, Payload: payload})
}

func (b *smBridge) send(typ string, payload any) {
	b.t.Helper()
	if err := b.write(typ, payload); err != nil {
		b.t.Fatalf("write %s: %v", typ, err)
	}
}

func (b *smBridge) sendAck(ack types.SessionModelAck) { b.t.Helper(); b.send("session_model_ack", ack) }

// heartbeat sends one heartbeat and returns once the hub has processed it
// (the read loop is in order, so every earlier frame was handled too).
func (b *smBridge) heartbeat() {
	b.t.Helper()
	if _, err := b.s.db.Exec(`UPDATE claws SET last_seen=NULL WHERE id=?`, b.clawID); err != nil {
		b.t.Fatal(err)
	}
	b.send("heartbeat", map[string]any{"gateway_healthy": true})
	smEventually(b.t, func() bool {
		var seen sql.NullString
		_ = b.s.db.QueryRow(`SELECT last_seen FROM claws WHERE id=?`, b.clawID).Scan(&seen)
		return seen.Valid
	}, "heartbeat processed")
}

// settleReports waits until every bridge report routed so far has been
// handled: a heartbeat orders the read loop, then the per-claw in-flight
// marker must be gone.
func (b *smBridge) settleReports() {
	b.t.Helper()
	b.heartbeat()
	smEventually(b.t, func() bool {
		_, busy := b.s.stageModelReportsInFlight.Load(b.clawID)
		return !busy
	}, "bridge report handled")
}

func (b *smBridge) all() []smFrame {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]smFrame(nil), b.frames...)
}

// sequence is the order of session_model and message frames ("model:<id>",
// "model:null", "message:<content>").
func (b *smBridge) sequence() []string {
	var out []string
	for _, f := range b.all() {
		switch f.Type {
		case "session_model":
			var p types.SessionModelPayload
			_ = json.Unmarshal(f.Payload, &p)
			out = append(out, "model:"+smWire(p))
		case "message":
			var m types.HubMessage
			_ = json.Unmarshal(f.Payload, &m)
			out = append(out, "message:"+m.Content)
		}
	}
	return out
}

func (b *smBridge) sessionModels() []types.SessionModelPayload {
	var out []types.SessionModelPayload
	for _, f := range b.all() {
		if f.Type == "session_model" {
			var p types.SessionModelPayload
			_ = json.Unmarshal(f.Payload, &p)
			out = append(out, p)
		}
	}
	return out
}

func (b *smBridge) messageFrames() []types.HubMessage {
	var out []types.HubMessage
	for _, f := range b.all() {
		if f.Type == "message" {
			var m types.HubMessage
			_ = json.Unmarshal(f.Payload, &m)
			out = append(out, m)
		}
	}
	return out
}

func (b *smBridge) waitSessionModels(n int) []types.SessionModelPayload {
	b.t.Helper()
	var got []types.SessionModelPayload
	smEventually(b.t, func() bool {
		got = b.sessionModels()
		return len(got) >= n
	}, fmt.Sprintf("%d session_model frames", n))
	return got
}

func (b *smBridge) waitSequence(n int) []string {
	b.t.Helper()
	var got []string
	smEventually(b.t, func() bool {
		got = b.sequence()
		return len(got) >= n
	}, fmt.Sprintf("%d session_model/message frames", n))
	return got
}

func smWire(p types.SessionModelPayload) string {
	if p.Model == nil {
		return "null"
	}
	return *p.Model
}

func smAck(p types.SessionModelPayload, status string) *types.SessionModelAck {
	ack := &types.SessionModelAck{RequestID: p.RequestID, Source: types.SessionModelSourceRequest, Generation: p.Generation, OK: true, Status: status}
	if p.Model != nil {
		ack.Model = *p.Model
	} else {
		ack.Model = smDefaultModel
	}
	return ack
}

func smApply(p types.SessionModelPayload) *types.SessionModelAck {
	return smAck(p, types.SessionModelStatusApplied)
}

func smStatus(status string) smReply {
	return func(p types.SessionModelPayload) *types.SessionModelAck { return smAck(p, status) }
}

func smReject(text string) smReply {
	return func(p types.SessionModelPayload) *types.SessionModelAck {
		return &types.SessionModelAck{RequestID: p.RequestID, Source: types.SessionModelSourceRequest, Generation: p.Generation,
			ErrorClass: types.SessionModelErrorPatchRejected, Error: text}
	}
}

func smTransient(p types.SessionModelPayload) *types.SessionModelAck {
	return &types.SessionModelAck{RequestID: p.RequestID, Source: types.SessionModelSourceRequest, Generation: p.Generation, Transient: true}
}

func smStale(bridgeGen int64) smReply {
	return func(p types.SessionModelPayload) *types.SessionModelAck {
		return &types.SessionModelAck{RequestID: p.RequestID, Source: types.SessionModelSourceRequest, Generation: bridgeGen, OK: true, Status: types.SessionModelStatusStale}
	}
}

func smWithhold(types.SessionModelPayload) *types.SessionModelAck { return nil }

// smSeq answers the i-th request with replies[i], and the rest with the last.
func smSeq(replies ...smReply) smReply {
	var mu sync.Mutex
	i := 0
	return func(p types.SessionModelPayload) *types.SessionModelAck {
		mu.Lock()
		r := replies[min(i, len(replies)-1)]
		i++
		mu.Unlock()
		return r(p)
	}
}

func smApplyReq(s *Server, clawID, stage, model string) stageModelOutcome {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.applyStageModel(ctx, stageModelRequest{ClawID: clawID, StageID: stage, Model: model})
}

// smAssertFallbackState checks the persisted side of one fallback: desired
// default at a generation above prevGen, model_fallback {requested, reason,
// [stage_id], at}, exactly one fallback event and one canonical notice.
func smAssertFallbackState(t *testing.T, s *Server, clawID string, prevGen int64, stage, requested, reason string) smRowState {
	t.Helper()
	row := smRow(t, s, clawID)
	if row.Desired != stageModelDefault {
		t.Errorf("desired_model = %q, want default", row.Desired)
	}
	if row.Gen <= prevGen {
		t.Errorf("fallback generation %d not above %d", row.Gen, prevGen)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(row.Fallback), &rec); err != nil {
		t.Fatalf("model_fallback %q: %v", row.Fallback, err)
	}
	if rec["requested"] != requested || rec["reason"] != reason {
		t.Errorf("model_fallback = %s, want requested %q reason %q", row.Fallback, requested, reason)
	}
	at, _ := rec["at"].(string)
	if _, err := time.Parse(time.RFC3339, at); err != nil {
		t.Errorf("model_fallback at %q: %v", at, err)
	}
	wantKeys := 3
	if stage != "" {
		wantKeys = 4
		if rec["stage_id"] != stage {
			t.Errorf("model_fallback stage_id = %v, want %q", rec["stage_id"], stage)
		}
	}
	if len(rec) != wantKeys {
		t.Errorf("model_fallback keys = %s, want requested, reason, at (+stage_id)", row.Fallback)
	}
	falls := smEventsWithStatus(t, s, clawID, stageModelStatusFallback)
	if len(falls) != 1 {
		t.Fatalf("fallback events = %d, want 1: %+v", len(falls), smEvents(t, s, clawID))
	}
	ev := falls[0]
	if ev.str("fallback_reason") != reason || ev.str("requested_model") != requested || ev.str("applied_model") != stageModelDefault || ev.gen() != row.Gen {
		t.Errorf("fallback event = %s, want reason %q requested %q applied default generation %d", ev.Raw, reason, requested, row.Gen)
	}
	notices := smNotices(t, s, clawID)
	if want := smFallbackNotice(stage, requested, reason); len(notices) != 1 || notices[0] != want {
		t.Errorf("notices = %q, want [%q]", notices, want)
	}
	return row
}

// ---- T-B3.9: dispatchSessionModel ----

func TestDispatchSessionModelAck(t *testing.T) {
	if sessionModelWait != 30*time.Second {
		t.Fatalf("sessionModelWait = %v, want the 30 s of NFR3", sessionModelWait)
	}
	s, ts := smServer(t, nil)
	smInsertClaw(t, s, "sm-dispatch-ack", smClawOpts{})
	b := smConnect(t, s, ts, "sm-dispatch-ack", true, nil)
	b.setReply(func(p types.SessionModelPayload) *types.SessionModelAck {
		// An ack for an unknown request arrives first: dropped, not delivered
		// to the waiting dispatch.
		_ = b.write("session_model_ack", types.SessionModelAck{RequestID: "unknown-request", Source: types.SessionModelSourceRequest, OK: false, Generation: p.Generation})
		return smAck(p, types.SessionModelStatusPending)
	})
	model := smOpenAIModel
	ack, err := s.dispatchSessionModel(context.Background(), s.liveClawConn("sm-dispatch-ack"), types.SessionModelPayload{Model: &model, Generation: 7, StageID: smStage})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !ack.OK || ack.Status != types.SessionModelStatusPending || ack.Generation != 7 || ack.RequestID == "" {
		t.Fatalf("ack = %+v, want the pending ack of this request", ack)
	}
	got := b.sessionModels()
	if len(got) != 1 || smWire(got[0]) != smOpenAIModel || got[0].Generation != 7 || got[0].StageID != smStage || got[0].RequestID != ack.RequestID {
		t.Fatalf("frames = %+v", got)
	}
	s.fileAckMu.Lock()
	left := len(s.sessionModelWaiters)
	s.fileAckMu.Unlock()
	if left != 0 {
		t.Fatalf("%d session_model waiters left", left)
	}
	if _, err := s.dispatchSessionModel(context.Background(), nil, types.SessionModelPayload{Generation: 1}); err != errClawNotConnected {
		t.Fatalf("dispatch without connection = %v, want errClawNotConnected", err)
	}
}

func TestDispatchSessionModelTimeout(t *testing.T) {
	s, ts := smServer(t, nil)
	smInsertClaw(t, s, "sm-dispatch-timeout", smClawOpts{})
	b := smConnect(t, s, ts, "sm-dispatch-timeout", true, smWithhold)
	_, err := s.dispatchSessionModelWithin(context.Background(), s.liveClawConn("sm-dispatch-timeout"), types.SessionModelPayload{Generation: 1}, 50*time.Millisecond)
	if err != errSessionModelTimeout {
		t.Fatalf("dispatch = %v, want errSessionModelTimeout", err)
	}
	if n := len(b.waitSessionModels(1)); n != 1 {
		t.Fatalf("frames = %d", n)
	}
	s.fileAckMu.Lock()
	left := len(s.sessionModelWaiters)
	s.fileAckMu.Unlock()
	if left != 0 {
		t.Fatalf("%d session_model waiters left after a timeout", left)
	}
}

func TestDispatchSessionModelDisconnect(t *testing.T) {
	s, ts := smServer(t, nil)
	smInsertClaw(t, s, "sm-dispatch-disc", smClawOpts{})
	b := smConnect(t, s, ts, "sm-dispatch-disc", true, nil)
	b.setReply(func(types.SessionModelPayload) *types.SessionModelAck {
		go b.conn.Close(websocket.StatusNormalClosure, "bridge gone")
		return nil
	})
	_, err := s.dispatchSessionModelWithin(context.Background(), s.liveClawConn("sm-dispatch-disc"), types.SessionModelPayload{Generation: 1}, time.Minute)
	if err != errClawDisconnected {
		t.Fatalf("dispatch = %v, want errClawDisconnected", err)
	}
}

func TestDispatchSessionModelCtxExpiry(t *testing.T) {
	s, ts := smServer(t, nil)
	smInsertClaw(t, s, "sm-dispatch-ctx", smClawOpts{})
	smConnect(t, s, ts, "sm-dispatch-ctx", true, smWithhold)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := s.dispatchSessionModelWithin(ctx, s.liveClawConn("sm-dispatch-ctx"), types.SessionModelPayload{Generation: 1}, time.Minute)
	if err != errSessionModelTimeout {
		t.Fatalf("dispatch = %v, want errSessionModelTimeout", err)
	}
}

// ---- T-B3.2: applyStageModel outcomes ----

func TestApplyStageModelOutcomeMapping(t *testing.T) {
	t.Run("applied", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "sm-out-applied", smClawOpts{})
		b := smConnect(t, s, ts, "sm-out-applied", true, smApply)
		smSetModelState(t, s, "sm-out-applied", smHaikuModel, 5, smHaikuModel)
		out := smApplyReq(s, "sm-out-applied", smStage, smOpenAIModel)
		row := smRow(t, s, "sm-out-applied")
		if out.Status != stageModelStatusApplied || out.Generation != row.Gen || row.Gen <= 5 {
			t.Fatalf("outcome = %+v, row %+v", out, row)
		}
		if row.Desired != smOpenAIModel || row.Applied != smOpenAIModel || row.Fallback != "" {
			t.Fatalf("row = %+v", row)
		}
		frames := b.sessionModels()
		if len(frames) != 1 || smWire(frames[0]) != smOpenAIModel || frames[0].Generation != row.Gen {
			t.Fatalf("frames = %+v", frames)
		}
		evs := smEvents(t, s, "sm-out-applied")
		if len(evs) != 1 || evs[0].str("status") != "applied" || evs[0].str("requested_model") != smOpenAIModel ||
			evs[0].str("previous_model") != smHaikuModel || evs[0].str("applied_model") != smOpenAIModel || evs[0].str("resolved_model") != smOpenAIModel {
			t.Fatalf("events = %+v", evs)
		}
		if len(smNotices(t, s, "sm-out-applied")) != 0 {
			t.Fatal("an applied switch published a notice")
		}
	})
	t.Run("pending", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "sm-out-pending", smClawOpts{})
		smConnect(t, s, ts, "sm-out-pending", true, smStatus(types.SessionModelStatusPending))
		out := smApplyReq(s, "sm-out-pending", smStage, smOpenAIModel)
		row := smRow(t, s, "sm-out-pending")
		if out.Status != stageModelStatusPending || row.Applied != smOpenAIModel || row.Desired != smOpenAIModel {
			t.Fatalf("outcome %+v row %+v", out, row)
		}
		if evs := smEvents(t, s, "sm-out-pending"); len(evs) != 1 || evs[0].str("status") != "pending" {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("not connected is deferred", func(t *testing.T) {
		s, _ := smServer(t, nil)
		smInsertClaw(t, s, "sm-out-nocc", smClawOpts{})
		out := smApplyReq(s, "sm-out-nocc", smStage, smOpenAIModel)
		row := smRow(t, s, "sm-out-nocc")
		if out.Status != stageModelStatusDeferred || row.Desired != smOpenAIModel || row.Gen == 0 || row.Applied != "" || row.Fallback != "" {
			t.Fatalf("outcome %+v row %+v", out, row)
		}
		if evs := smEvents(t, s, "sm-out-nocc"); len(evs) != 1 || evs[0].str("status") != "deferred" {
			t.Fatalf("events = %+v", evs)
		}
		if len(smNotices(t, s, "sm-out-nocc")) != 0 {
			t.Fatal("deferred published a notice")
		}
	})
	t.Run("transient is deferred", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "sm-out-transient", smClawOpts{})
		smConnect(t, s, ts, "sm-out-transient", true, smTransient)
		out := smApplyReq(s, "sm-out-transient", smStage, smOpenAIModel)
		row := smRow(t, s, "sm-out-transient")
		if out.Status != stageModelStatusDeferred || row.Desired != smOpenAIModel || row.Applied != "" || row.Fallback != "" {
			t.Fatalf("outcome %+v row %+v", out, row)
		}
	})
	t.Run("timeout falls back and resets after the stuck frame", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "sm-out-timeout", smClawOpts{Applied: smHaikuModel})
		b := smConnect(t, s, ts, "sm-out-timeout", true, smSeq(smWithhold, smApply))
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		out := s.applyStageModel(ctx, stageModelRequest{ClawID: "sm-out-timeout", StageID: smStage, Model: smOpenAIModel})
		if out.Status != stageModelStatusFallback || out.Reason != stageModelReasonTimeout {
			t.Fatalf("outcome = %+v", out)
		}
		frames := b.waitSessionModels(2)
		row := smAssertFallbackState(t, s, "sm-out-timeout", frames[0].Generation, smStage, smOpenAIModel, stageModelReasonTimeout)
		if smWire(frames[0]) != smOpenAIModel || smWire(frames[1]) != "null" || frames[1].Generation != row.Gen || frames[1].Generation <= frames[0].Generation {
			t.Fatalf("frames = %+v", frames)
		}
		smEventually(t, func() bool { return smRow(t, s, "sm-out-timeout").Applied == stageModelDefault }, "reset ack confirms default")
	})
	t.Run("rejection resets under the lock", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "sm-out-reject", smClawOpts{Applied: smHaikuModel})
		b := smConnect(t, s, ts, "sm-out-reject", true, smSeq(smReject("codex harness refused the model"), smApply))
		out := smApplyReq(s, "sm-out-reject", smStage, smOpenAIModel)
		if out.Status != stageModelStatusFallback || out.Reason != stageModelReasonPatchRejected {
			t.Fatalf("outcome = %+v", out)
		}
		frames := b.sessionModels()
		row := smAssertFallbackState(t, s, "sm-out-reject", frames[0].Generation, smStage, smOpenAIModel, stageModelReasonPatchRejected)
		// The reset is dispatched and confirmed before applyStageModel returns.
		if len(frames) != 2 || smWire(frames[1]) != "null" || frames[1].Generation != row.Gen || row.Applied != stageModelDefault {
			t.Fatalf("frames %+v row %+v", frames, row)
		}
		ev := smEventsWithStatus(t, s, "sm-out-reject", "fallback")[0]
		if ev.str("error_class") != "patch_rejected" || !strings.Contains(ev.str("error"), "codex harness refused") {
			t.Fatalf("event = %s", ev.Raw)
		}
	})
	t.Run("rejected reset still falls back", func(t *testing.T) {
		s, ts := smServer(t, nil)
		smInsertClaw(t, s, "sm-out-reject2", smClawOpts{Applied: smHaikuModel})
		b := smConnect(t, s, ts, "sm-out-reject2", true, smSeq(smReject("first refusal"), smReject("reset refusal")))
		out := smApplyReq(s, "sm-out-reject2", smStage, smOpenAIModel)
		if out.Status != stageModelStatusFallback || out.Reason != stageModelReasonPatchRejected {
			t.Fatalf("outcome = %+v", out)
		}
		row := smAssertFallbackState(t, s, "sm-out-reject2", b.sessionModels()[0].Generation, smStage, smOpenAIModel, stageModelReasonPatchRejected)
		if row.Applied != smHaikuModel {
			t.Fatalf("applied_model = %q, want the unconfirmed previous model", row.Applied)
		}
		ev := smEventsWithStatus(t, s, "sm-out-reject2", "fallback")[0]
		if !strings.Contains(ev.str("error"), "reset rejected") || !strings.Contains(ev.str("error"), "first refusal") {
			t.Fatalf("event error = %q, want the reset failure and the original error", ev.str("error"))
		}
		if _, ok := ev.Detail["reset_error"]; ok {
			t.Fatalf("event carries reset_error: %s", ev.Raw)
		}
	})
}

// T-B3.30: a stale ack is re-stamped once above the bridge generation; a
// second stale falls back with stale_generation.
func TestStaleAckRestampedOnce(t *testing.T) {
	near := time.Now().Add(time.Hour).UnixNano()
	far := time.Now().Add(48 * time.Hour).UnixNano()
	for _, tc := range []struct {
		name      string
		bridgeGen int64
		twice     bool
	}{
		{"restamp above the bridge", near, false},
		{"second stale falls back", near, true},
		{"future bridge generation ignored", far, false},
		{"future bridge generation, second stale", far, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ts := smServer(t, nil)
			const id = "sm-stale"
			smInsertClaw(t, s, id, smClawOpts{})
			replies := []smReply{smStale(tc.bridgeGen), smApply}
			if tc.twice {
				replies = []smReply{smStale(tc.bridgeGen), smStale(tc.bridgeGen), smApply}
			}
			b := smConnect(t, s, ts, id, true, smSeq(replies...))
			out := smApplyReq(s, id, smStage, smOpenAIModel)
			frames := b.sessionModels()
			if len(frames) < 2 || smWire(frames[1]) != smOpenAIModel || frames[1].Generation <= frames[0].Generation {
				t.Fatalf("frames = %+v", frames)
			}
			if tc.bridgeGen == near && frames[1].Generation <= tc.bridgeGen {
				t.Fatalf("re-stamp %d not above the bridge generation %d", frames[1].Generation, tc.bridgeGen)
			}
			if tc.bridgeGen == far && frames[1].Generation >= tc.bridgeGen {
				t.Fatalf("re-stamp %d adopted a generation 48 h ahead", frames[1].Generation)
			}
			if !tc.twice {
				row := smRow(t, s, id)
				if out.Status != stageModelStatusApplied || len(frames) != 2 || row.Gen != frames[1].Generation || row.Applied != smOpenAIModel {
					t.Fatalf("outcome %+v frames %+v row %+v", out, frames, row)
				}
				if len(smEventsWithStatus(t, s, id, "superseded")) != 0 {
					t.Fatal("a stale ack produced superseded")
				}
				return
			}
			if out.Status != stageModelStatusFallback || out.Reason != stageModelReasonStaleGeneration {
				t.Fatalf("outcome = %+v", out)
			}
			frames = b.waitSessionModels(3)
			row := smAssertFallbackState(t, s, id, frames[1].Generation, smStage, smOpenAIModel, stageModelReasonStaleGeneration)
			if smWire(frames[2]) != "null" || frames[2].Generation != row.Gen {
				t.Fatalf("reset frame = %+v", frames[2])
			}
			if tc.bridgeGen == near && row.Gen <= tc.bridgeGen {
				t.Fatalf("stale_generation reset %d not above the bridge generation %d", row.Gen, tc.bridgeGen)
			}
			if tc.bridgeGen == far && row.Gen >= tc.bridgeGen {
				t.Fatalf("stale_generation reset %d adopted a generation 48 h ahead", row.Gen)
			}
		})
	}
}

// T-B3.3: every P6 trigger ends in exactly one fallback: desired default at a
// new generation, one event, one notice, the reset frame when the bridge can
// take it, limit_key back on the default provider, and never an agent stop.
func TestFallbackToDefaultFromEveryTrigger(t *testing.T) {
	type preflight struct {
		name, model, reason string
		opts                smClawOpts
		capable             bool
		cfg                 *types.HubConfig
		setup               func(t *testing.T, s *Server, id string)
	}
	withFireworks := &types.HubConfig{LLMKeys: smKeys()}
	for _, tc := range []preflight{
		{name: "reset on a bridge without capability", model: "", reason: stageModelReasonBridgeLacksCapability,
			setup: func(t *testing.T, s *Server, id string) { smSetModelState(t, s, id, smOpenAIModel, 10, smOpenAIModel) }},
		{name: "invalid model", model: "openai/gpt$(id)", reason: stageModelReasonInvalidModel, capable: true},
		{name: "provider not in claw", model: smOpenAIModel, reason: stageModelReasonProviderNotInClaw, capable: true,
			opts: smClawOpts{Providers: `["anthropic"]`}},
		{name: "no key", model: "fireworks/accounts/fireworks/models/x", reason: stageModelReasonNoKey, capable: true, cfg: withFireworks,
			opts: smClawOpts{Providers: `["anthropic","openai","fireworks"]`, StageModels: `["fireworks/accounts/fireworks/models/x"]`}},
		{name: "provider not registered", model: "grok/grok-4", reason: stageModelReasonProviderNotRegistered, capable: true,
			opts: smClawOpts{Providers: `["anthropic","openai","grok"]`, StageModels: `["grok/grok-4"]`}},
		{name: "not seeded", model: "openai/gpt-5.4-mini", reason: stageModelReasonNotSeeded, capable: true},
		{name: "anthropic id not seeded", model: "anthropic/claude-opus-4-1", reason: stageModelReasonNotSeeded, capable: true},
		{name: "provider limited", model: smOpenAIModel, reason: stageModelReasonProviderLimited, capable: true,
			setup: func(t *testing.T, s *Server, id string) {
				smInsertLimitRecord(t, s, smOpenAIKey, time.Now().Add(time.Hour), false)
			}},
		{name: "bridge lacks capability", model: smOpenAIModel, reason: stageModelReasonBridgeLacksCapability},
	} {
		t.Run("stage/"+tc.name, func(t *testing.T) {
			s, ts := smServer(t, tc.cfg)
			const id = "sm-trigger"
			opts := tc.opts
			if tc.reason != stageModelReasonProviderLimited {
				opts.LimitKey = smOpenAIKey
			}
			smInsertClaw(t, s, id, opts)
			b := smConnect(t, s, ts, id, tc.capable, smApply)
			if tc.setup != nil {
				tc.setup(t, s, id)
			}
			before := smRow(t, s, id)
			out := smApplyReq(s, id, smStage, tc.model)
			if out.Status != stageModelStatusFallback || out.Reason != tc.reason {
				t.Fatalf("outcome = %+v, want fallback %s", out, tc.reason)
			}
			requested := tc.model
			if requested == "" {
				requested = stageModelDefault
			}
			row := smAssertFallbackState(t, s, id, before.Gen, smStage, requested, tc.reason)
			if row.LimitKey.Valid {
				t.Errorf("limit_key = %q, want NULL (default provider is the claw's own key)", row.LimitKey.String)
			}
			frames := b.sessionModels()
			if tc.capable {
				// The reset is sent asynchronously; wait for it.
				frames = b.waitSessionModels(1)
				if len(frames) != 1 || smWire(frames[0]) != "null" || frames[0].Generation != row.Gen {
					t.Fatalf("frames = %+v, want one reset at %d", frames, row.Gen)
				}
				smEventually(t, func() bool { return smRow(t, s, id).Applied == stageModelDefault }, "reset confirmed")
			} else if len(frames) != 0 {
				t.Fatalf("frames to a bridge without session.model: %+v", frames)
			}
		})
	}

	// Origins other than the stage preflight.
	const desired = smOpenAIModel
	t.Run("register rejected", func(t *testing.T) {
		s, ts := smServer(t, nil)
		const id = "sm-trigger-reg"
		smInsertClaw(t, s, id, smClawOpts{Desired: desired, Gen: 100, Applied: desired, LimitKey: smOpenAIKey})
		b := smConnect(t, s, ts, id, true, smSeq(smReject("rejected on register"), smApply))
		smWaitEvents(t, s, id, 1)
		row := smAssertFallbackState(t, s, id, 100, "", desired, stageModelReasonPatchRejected)
		frames := b.waitSessionModels(2)
		if smWire(frames[0]) != desired || frames[0].Generation != 100 || smWire(frames[1]) != "null" || frames[1].Generation != row.Gen {
			t.Fatalf("frames = %+v", frames)
		}
		if ev := smEvents(t, s, id)[0]; ev.str("origin") != "register" || ev.str("error_class") != "patch_rejected" {
			t.Fatalf("event = %s", ev.Raw)
		}
		smEventually(t, func() bool { return !smRow(t, s, id).LimitKey.Valid }, "limit_key back on the default")
	})
	t.Run("register without capability", func(t *testing.T) {
		s, ts := smServer(t, nil)
		const id = "sm-trigger-regcap"
		smInsertClaw(t, s, id, smClawOpts{Desired: desired, Gen: 100, Applied: desired})
		b := smConnect(t, s, ts, id, false, smApply)
		smWaitEvents(t, s, id, 1)
		smAssertFallbackState(t, s, id, 100, "", desired, stageModelReasonBridgeLacksCapability)
		if frames := b.sessionModels(); len(frames) != 0 {
			t.Fatalf("frames to a bridge without session.model: %+v", frames)
		}
	})
	for _, rep := range []struct {
		name     string
		ack      types.SessionModelAck
		origin   string
		reason   string
		atDefaul bool
	}{
		{"reapply fell_back", types.SessionModelAck{Source: types.SessionModelSourceReapply, FellBack: true, Status: types.SessionModelStatusFellBack, ErrorClass: "patch_rejected", Model: desired}, "reapply", "patch_rejected", true},
		{"turn fell_back", types.SessionModelAck{Source: types.SessionModelSourceTurn, OK: true, FellBack: true, Status: types.SessionModelStatusFellBack, ErrorClass: "unknown_model", Model: desired}, "turn", "unknown_model", true},
		{"turn not ok", types.SessionModelAck{Source: types.SessionModelSourceTurn, ErrorClass: "missing_auth", Model: desired}, "turn", "missing_auth", false},
	} {
		t.Run(rep.name, func(t *testing.T) {
			s, ts := smServer(t, nil)
			const id = "sm-trigger-report"
			smInsertClaw(t, s, id, smClawOpts{})
			b := smConnect(t, s, ts, id, true, smWithhold)
			smSetModelState(t, s, id, desired, 200, desired)
			ack := rep.ack
			ack.Generation = 200
			b.sendAck(ack)
			smWaitEvents(t, s, id, 1)
			stage := ""
			if rep.origin == "turn" {
				stage = smStage // the claw's current v1 stage
			}
			row := smAssertFallbackState(t, s, id, 200, stage, desired, rep.reason)
			if wantApplied := map[bool]string{true: stageModelDefault, false: desired}[rep.atDefaul]; row.Applied != wantApplied {
				t.Errorf("applied_model = %q, want %q", row.Applied, wantApplied)
			}
			ev := smEvents(t, s, id)[0]
			if ev.str("origin") != rep.origin || ev.str("bridge_model") != desired {
				t.Errorf("event = %s", ev.Raw)
			}
			// The reset frame goes out even when the bridge already patched null.
			frames := b.waitSessionModels(1)
			if smWire(frames[0]) != "null" || frames[0].Generation != row.Gen {
				t.Fatalf("frames = %+v", frames)
			}
		})
	}
	t.Run("v2 claw_unreachable", func(t *testing.T) {
		s, _ := smServer(t, nil)
		const id = "sm-trigger-v2"
		smInsertClaw(t, s, id, smClawOpts{Desired: desired, Gen: 300})
		out := s.fallbackToDefault(context.Background(), fallbackInput{ClawID: id, StageID: "build", Origin: stageModelOriginStage,
			Requested: desired, Reason: stageModelReasonClawUnreachable, FaultGen: 300, Wait: true})
		if out.Status != stageModelStatusFallback || out.Reason != stageModelReasonClawUnreachable || !out.ResetUnconfirmed {
			t.Fatalf("outcome = %+v", out)
		}
		smAssertFallbackState(t, s, id, 300, "build", desired, stageModelReasonClawUnreachable)
		ev := smEvents(t, s, id)[0]
		if ev.str("error") != "reset not sent: claw not connected" {
			t.Errorf("event error = %q", ev.str("error"))
		}
		if _, ok := ev.Detail["reset_unconfirmed"]; ok {
			t.Errorf("event carries reset_unconfirmed: %s", ev.Raw)
		}
	})
}

// T-B3.4: a bridge report for an older generation never undoes a newer stage.
func TestFallbackToDefaultSupersededByNewerGeneration(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-superseded-report"
	smInsertClaw(t, s, id, smClawOpts{})
	b := smConnect(t, s, ts, id, true, smApply)
	smSetModelState(t, s, id, smHaikuModel, 501, smHaikuModel)
	for _, ack := range []types.SessionModelAck{
		{Source: types.SessionModelSourceReapply, FellBack: true, ErrorClass: "patch_rejected", Generation: 500},
		{Source: types.SessionModelSourceTurn, OK: true, FellBack: true, ErrorClass: "unknown_model", Generation: 500},
	} {
		b.sendAck(ack)
		b.settleReports()
	}
	if row := smRow(t, s, id); row.Desired != smHaikuModel || row.Gen != 501 || row.Applied != smHaikuModel || row.Fallback != "" {
		t.Fatalf("row = %+v", row)
	}
	if len(smEvents(t, s, id)) != 0 || len(smNotices(t, s, id)) != 0 || len(b.sessionModels()) != 0 {
		t.Fatal("a superseded report acted")
	}
}

// T-B3.5: after a fallback, the next stage with a usable model switches.
func TestNextStageWithModelTriesAgainAfterFallback(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-next-stage"
	smInsertClaw(t, s, id, smClawOpts{})
	smConnect(t, s, ts, id, true, smApply)
	if out := smApplyReq(s, id, smStage, "openai/gpt-5.4-mini"); out.Status != stageModelStatusFallback || out.Reason != stageModelReasonNotSeeded {
		t.Fatalf("stage 1 = %+v", out)
	}
	if smRow(t, s, id).Fallback == "" {
		t.Fatal("model_fallback not set")
	}
	if _, err := s.db.Exec(`UPDATE claws SET pipeline_stage='implement' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	out := smApplyReq(s, id, "implement", smOpenAIModel)
	row := smRow(t, s, id)
	if out.Status != stageModelStatusApplied || row.Applied != smOpenAIModel || row.Fallback != "" {
		t.Fatalf("stage 2 = %+v, row %+v", out, row)
	}
}

// T-B3.6: one switch at a time per claw, claws in parallel.
func TestApplyStageModelSerializedPerClaw(t *testing.T) {
	s, ts := smServer(t, nil)
	smInsertClaw(t, s, "sm-serial-a", smClawOpts{})
	smInsertClaw(t, s, "sm-serial-b", smClawOpts{})
	a := smConnect(t, s, ts, "sm-serial-a", true, smWithhold)
	smConnect(t, s, ts, "sm-serial-b", true, smApply)

	first := make(chan stageModelOutcome, 1)
	go func() { first <- smApplyReq(s, "sm-serial-a", smStage, smOpenAIModel) }()
	held := a.waitSessionModels(1)[0]
	second := make(chan stageModelOutcome, 1)
	go func() { second <- smApplyReq(s, "sm-serial-a", smStage, smHaikuModel) }()

	// Another claw switches while claw A's switch waits.
	if out := smApplyReq(s, "sm-serial-b", smStage, smOpenAIModel); out.Status != stageModelStatusApplied {
		t.Fatalf("claw B = %+v", out)
	}
	if n := len(a.sessionModels()); n != 1 {
		t.Fatalf("claw A frames while its first switch waits = %d, want 1", n)
	}
	a.setReply(smApply)
	a.sendAck(*smApply(held))
	o1, o2 := <-first, <-second
	if o1.Status != stageModelStatusApplied || o2.Status != stageModelStatusApplied || o2.Generation <= o1.Generation {
		t.Fatalf("outcomes = %+v, %+v", o1, o2)
	}
	frames := a.sessionModels()
	if len(frames) != 2 || smWire(frames[1]) != smHaikuModel || frames[1].Generation <= frames[0].Generation {
		t.Fatalf("frames = %+v", frames)
	}
	if row := smRow(t, s, "sm-serial-a"); row.Desired != smHaikuModel || row.Applied != smHaikuModel || row.Gen != o2.Generation {
		t.Fatalf("row = %+v", row)
	}
}

// T-B3.25: a lock wait that outlives the caller is unconfirmed, not a
// fallback: nothing written or sent, one event, one notice.
func TestApplyStageModelLockTimeoutUnconfirmed(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-lock-timeout"
	smInsertClaw(t, s, id, smClawOpts{})
	b := smConnect(t, s, ts, id, true, smApply)
	smSetModelState(t, s, id, smHaikuModel, 40, smHaikuModel)
	unlock, ok := s.lockStageModel(context.Background(), id)
	if !ok {
		t.Fatal("lock")
	}
	defer unlock()
	before := smRow(t, s, id)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	out := s.applyStageModel(ctx, stageModelRequest{ClawID: id, StageID: smStage, Model: smOpenAIModel})
	if out.Status != stageModelStatusUnconfirmed || out.Reason != stageModelReasonLockTimeout {
		t.Fatalf("outcome = %+v", out)
	}
	if after := smRow(t, s, id); after != before {
		t.Fatalf("row changed: %+v -> %+v", before, after)
	}
	if len(b.sessionModels()) != 0 {
		t.Fatal("frame sent on lock timeout")
	}
	evs := smEvents(t, s, id)
	if len(evs) != 1 || evs[0].str("status") != "unconfirmed" || evs[0].str("fallback_reason") != "lock_timeout" {
		t.Fatalf("events = %+v", evs)
	}
	if _, ok := evs[0].Detail["reason"]; ok {
		t.Fatalf("event has a reason key: %s", evs[0].Raw)
	}
	want := fmt.Sprintf("[hub] ⚠ Model switch for stage %q could not be confirmed; continuing.", smStage)
	if notices := smNotices(t, s, id); len(notices) != 1 || notices[0] != want {
		t.Fatalf("notices = %q", notices)
	}
}

// T-B3.7: applied_model only follows an ack for the current generation, and a
// reset is stored as default, never as the resolved id.
func TestAppliedModelGuardedByGeneration(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-guarded"
	smInsertClaw(t, s, id, smClawOpts{Desired: smOpenAIModel, Gen: 20, Applied: smHaikuModel})
	if s.setAppliedModelIfGeneration(id, 19) {
		t.Fatal("an older generation confirmed the applied model")
	}
	if row := smRow(t, s, id); row.Applied != smHaikuModel {
		t.Fatalf("applied_model = %q", row.Applied)
	}
	smConnect(t, s, ts, id, true, smApply) // re-send at 20 (acked) happens on register
	smWaitEvents(t, s, id, 1)
	out := smApplyReq(s, id, smStage, "")
	row := smRow(t, s, id)
	if out.Status != stageModelStatusApplied || row.Desired != stageModelDefault || row.Applied != stageModelDefault {
		t.Fatalf("reset outcome %+v row %+v", out, row)
	}
	last := smEvents(t, s, id)
	if ev := last[len(last)-1]; ev.str("applied_model") != stageModelDefault || ev.str("resolved_model") != smDefaultModel {
		t.Fatalf("reset event = %s", ev.Raw)
	}
}

// T-B3.8: superseded comes only from the hub's own stage re-read.
func TestApplyStageModelSupersededBeforeLock(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-superseded"
	smInsertClaw(t, s, id, smClawOpts{Stage: "implement", Desired: smHaikuModel, Gen: 9, Applied: smHaikuModel})
	b := smConnect(t, s, ts, id, true, smApply)
	smWaitEvents(t, s, id, 1) // register re-send
	before := smRow(t, s, id)
	out := smApplyReq(s, id, smStage, smOpenAIModel)
	if out.Status != stageModelStatusSuperseded {
		t.Fatalf("outcome = %+v", out)
	}
	if after := smRow(t, s, id); after != before {
		t.Fatalf("row changed: %+v -> %+v", before, after)
	}
	if n := len(b.sessionModels()); n != 1 {
		t.Fatalf("session_model frames = %d, want only the register re-send", n)
	}
	if evs := smEventsWithStatus(t, s, id, "superseded"); len(evs) != 1 || evs[0].str("origin") != "stage" {
		t.Fatalf("superseded events = %+v", evs)
	}
}

// T-B3.8: a bridge re-registering during a switch gets the new value on
// register, and the switch re-dispatches once on the new connection.
func TestApplyStageModelReregisterDuringSwitch(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-rereg"
	smInsertClaw(t, s, id, smClawOpts{})
	old := smConnect(t, s, ts, id, true, smWithhold)
	result := make(chan stageModelOutcome, 1)
	go func() { result <- smApplyReq(s, id, smStage, smOpenAIModel) }()
	stuck := old.waitSessionModels(1)[0]

	fresh := smConnect(t, s, ts, id, true, smApply)
	out := <-result
	if out.Status != stageModelStatusApplied || out.Generation != stuck.Generation {
		t.Fatalf("outcome = %+v, stuck frame %+v", out, stuck)
	}
	frames := fresh.waitSessionModels(2)
	for i, f := range frames {
		if smWire(f) != smOpenAIModel || f.Generation != stuck.Generation {
			t.Fatalf("new connection frame %d = %+v, want the new value at %d", i, f, stuck.Generation)
		}
	}
	if fresh.sequence()[0] != "model:"+smOpenAIModel {
		t.Fatalf("first frame on the new connection = %v", fresh.sequence())
	}
	if row := smRow(t, s, id); row.Applied != smOpenAIModel {
		t.Fatalf("row = %+v", row)
	}
}

// T-B3.16 / P5 at the switch level: a reset is sent to a capable bridge even
// when the stored intent is already the default, and skipped for an old one.
func TestApplyStageModelResetNeverInherits(t *testing.T) {
	for _, tc := range []struct {
		name, desired string
		capable       bool
		want          string
		wantFrame     bool
	}{
		{"previous model, capable", smOpenAIModel, true, stageModelStatusApplied, true},
		{"never switched, capable", "", true, stageModelStatusApplied, true},
		{"default, capable", stageModelDefault, true, stageModelStatusApplied, true},
		{"never switched, old bridge", "", false, stageModelStatusUnchanged, false},
		{"default, old bridge", stageModelDefault, false, stageModelStatusUnchanged, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ts := smServer(t, nil)
			const id = "sm-reset"
			smInsertClaw(t, s, id, smClawOpts{})
			b := smConnect(t, s, ts, id, tc.capable, smApply)
			gen := int64(0)
			if tc.desired != "" {
				gen = 50
			}
			smSetModelState(t, s, id, tc.desired, gen, tc.desired)
			out := smApplyReq(s, id, smStage, "")
			if out.Status != tc.want {
				t.Fatalf("outcome = %+v, want %s", out, tc.want)
			}
			frames := b.sessionModels()
			if tc.wantFrame != (len(frames) == 1) || (tc.wantFrame && smWire(frames[0]) != "null") {
				t.Fatalf("frames = %+v", frames)
			}
			row := smRow(t, s, id)
			if tc.wantFrame && (row.Desired != stageModelDefault || row.Applied != stageModelDefault) {
				t.Fatalf("row = %+v", row)
			}
			if !tc.wantFrame && (row.Desired != tc.desired || row.Gen != gen) {
				t.Fatalf("unchanged reset wrote the row: %+v", row)
			}
		})
	}
}
