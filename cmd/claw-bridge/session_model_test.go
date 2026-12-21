package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/elasticclaw/elasticclaw/pkg/types"

	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

// ─── fake gateway (04 §9.2) ──────────────────────────────────────────────────

// gwCall is one request the fake gateway received, in arrival order.
type gwCall struct {
	Method string
	Params map[string]interface{}
}

func (c gwCall) param(key string) string {
	s, _ := c.Params[key].(string)
	return s
}

// patchModel reports the sessions.patch model param; null reports isNull.
func (c gwCall) patchModel() (model string, isNull bool) {
	v, present := c.Params["model"]
	if !present {
		return "", false
	}
	if v == nil {
		return "", true
	}
	s, _ := v.(string)
	return s, false
}

// gwStep scripts the answer to one request of a method.
type gwStep struct {
	release   <-chan struct{} // answer only once closed; later requests are still read and recorded
	delay     time.Duration   // answer after this delay, off the reader
	errCode   string          // answer with a res error
	errMsg    string
	closeConn bool        // close the connection instead of answering (transport error)
	payload   interface{} // res payload

	// sessions.send only: once accepted, the turn ends with turnError, or
	// streams reply and ends. closeAfterAccept drops the connection mid-turn;
	// closeAfterError drops it right after the turnError event.
	holdTurn         <-chan struct{}
	streamed         string
	turnError        string
	reply            string
	closeAfterAccept bool
	closeAfterError  bool
}

type fakeGateway struct {
	srv *httptest.Server

	mu       sync.Mutex
	calls    []gwCall
	script   map[string][]gwStep
	conns    []*websocket.Conn
	created  int
	inPatch  int
	maxPatch int
	changed  chan struct{}
	hook     func(gwCall) // runs on the reader when a call is recorded
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	fg := &fakeGateway{script: map[string][]gwStep{}, changed: make(chan struct{})}
	fg.srv = httptest.NewServer(http.HandlerFunc(fg.serve))
	t.Cleanup(func() {
		fg.mu.Lock()
		conns := fg.conns
		fg.mu.Unlock()
		for _, conn := range conns {
			conn.CloseNow()
		}
		fg.srv.Close()
	})
	return fg
}

func (fg *fakeGateway) on(method string, steps ...gwStep) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	fg.script[method] = append(fg.script[method], steps...)
}

func (fg *fakeGateway) setHook(hook func(gwCall)) {
	fg.mu.Lock()
	fg.hook = hook
	fg.mu.Unlock()
}

func (fg *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	fg.mu.Lock()
	fg.conns = append(fg.conns, conn)
	fg.mu.Unlock()
	defer conn.CloseNow()

	var writeMu sync.Mutex
	write := func(frame gwFrame) {
		writeMu.Lock()
		defer writeMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = wsjson.Write(ctx, conn, frame)
	}
	// A handshake client reads the challenge first; a bare read loop ignores it.
	write(gwFrame{Type: "event", Event: "connect.challenge", Payload: mustJSON(map[string]string{"nonce": "nonce"})})
	for {
		var req gwFrame
		if err := wsjson.Read(context.Background(), conn, &req); err != nil {
			return
		}
		if req.Type != "req" {
			continue
		}
		switch req.Method {
		case "connect", "sessions.describe", "sessions.list":
			// Handshake and background polls (setReady, refreshContextUsage)
			// are not part of the asserted sequences.
			write(gwFrame{Type: "res", ID: req.ID, OK: true})
			continue
		}
		call, step, payload := fg.record(req)
		if step.closeConn {
			conn.CloseNow()
			return
		}
		answer := func() {
			if step.release != nil {
				<-step.release
			}
			if step.delay > 0 {
				time.Sleep(step.delay)
			}
			if call.Method == "sessions.patch" {
				fg.mu.Lock()
				fg.inPatch--
				fg.mu.Unlock()
			}
			if step.errCode != "" || step.errMsg != "" {
				write(gwFrame{Type: "res", ID: req.ID, Error: &gwError{Code: step.errCode, Message: step.errMsg}})
				return
			}
			write(gwFrame{Type: "res", ID: req.ID, OK: true, Payload: mustJSON(payload)})
			if call.Method != "sessions.send" {
				return
			}
			if step.holdTurn != nil {
				<-step.holdTurn
			}
			if step.closeAfterAccept {
				conn.CloseNow()
				return
			}
			key := call.param("key")
			event := func(stream string, data map[string]interface{}) {
				write(gwFrame{Type: "event", Event: "agent", Payload: mustJSON(map[string]interface{}{
					"stream": stream, "sessionKey": key, "data": data,
				})})
			}
			if step.streamed != "" {
				event("assistant", map[string]interface{}{"delta": step.streamed})
			}
			if step.turnError != "" {
				event("lifecycle", map[string]interface{}{"phase": "error", "error": step.turnError})
				if step.closeAfterError {
					conn.CloseNow()
				}
				return
			}
			reply := step.reply
			if reply == "" {
				reply = "done"
			}
			event("assistant", map[string]interface{}{"delta": reply})
			event("lifecycle", map[string]interface{}{"phase": "end"})
		}
		if step.release != nil || step.delay > 0 || step.holdTurn != nil {
			go answer()
		} else {
			answer()
		}
	}
}

func (fg *fakeGateway) record(req gwFrame) (gwCall, gwStep, interface{}) {
	call := gwCall{Method: req.Method, Params: map[string]interface{}{}}
	_ = json.Unmarshal(req.Params, &call.Params)

	fg.mu.Lock()
	fg.calls = append(fg.calls, call)
	close(fg.changed)
	fg.changed = make(chan struct{})
	var step gwStep
	if steps := fg.script[req.Method]; len(steps) > 0 {
		step = steps[0]
		fg.script[req.Method] = steps[1:]
	}
	payload := step.payload
	switch req.Method {
	case "sessions.patch":
		fg.inPatch++
		if fg.inPatch > fg.maxPatch {
			fg.maxPatch = fg.inPatch
		}
		if payload == nil {
			payload = resolvedPatchPayload(call)
		}
	case "sessions.create":
		fg.created++
		if payload == nil {
			payload = map[string]string{"key": fmt.Sprintf("created-%d", fg.created)}
		}
	}
	hook := fg.hook
	fg.mu.Unlock()
	if hook != nil {
		hook(call)
	}
	return call, step, payload
}

// resolvedPatchPayload mirrors OpenClaw's sessions.patch result shape.
func resolvedPatchPayload(call gwCall) map[string]interface{} {
	model, isNull := call.patchModel()
	provider, name := "anthropic", "claude-sonnet-4-6"
	if !isNull {
		if i := strings.Index(model, "/"); i > 0 {
			provider, name = model[:i], model[i+1:]
		}
	}
	return map[string]interface{}{"ok": true, "key": call.param("key"),
		"resolved": map[string]string{"modelProvider": provider, "model": name}}
}

func (fg *fakeGateway) recorded() []gwCall {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return append([]gwCall(nil), fg.calls...)
}

func (fg *fakeGateway) methods() []string {
	var out []string
	for _, call := range fg.recorded() {
		out = append(out, call.Method)
	}
	return out
}

func (fg *fakeGateway) callsOf(method string) []gwCall {
	var out []gwCall
	for _, call := range fg.recorded() {
		if call.Method == method {
			out = append(out, call)
		}
	}
	return out
}

func (fg *fakeGateway) assertMethods(t *testing.T, want ...string) {
	t.Helper()
	if got := fg.methods(); !reflect.DeepEqual(got, want) && !(len(got) == 0 && len(want) == 0) {
		t.Fatalf("gateway requests = %v, want %v", got, want)
	}
}

// waitFor blocks until the gateway recorded n calls of method.
func (fg *fakeGateway) waitFor(t *testing.T, method string, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		fg.mu.Lock()
		count := 0
		for _, call := range fg.calls {
			if call.Method == method {
				count++
			}
		}
		changed := fg.changed
		fg.mu.Unlock()
		if count >= n {
			return
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("gateway saw %d %s request(s), want %d (requests %v)", count, method, n, fg.methods())
		}
	}
}

func (fg *fakeGateway) wsURL() string { return "ws" + strings.TrimPrefix(fg.srv.URL, "http") }

// client returns a gatewayClient that performs the full handshake.
func (fg *fakeGateway) client(t *testing.T) *gatewayClient {
	return &gatewayClient{
		addr:  strings.TrimPrefix(fg.srv.URL, "http://"),
		token: "token",
		device: &deviceIdentity{
			DeviceID:      "device-1",
			PublicKeyPem:  testPEM("PUBLIC KEY"),
			PrivateKeyPem: testPEM("PRIVATE KEY"),
		},
		home: t.TempDir(),
	}
}

// dial returns a ready session on key with a running read loop and no
// gateway client, as in TestInjectGatewayNudgeSendsOnActiveSessionMidTurn.
func (fg *fakeGateway) dial(t *testing.T, key string) *gatewaySession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, fg.wsURL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	gs := &gatewaySession{sessionKey: key, ready: true, conn: conn, pending: make(map[string]chan gwFrame)}
	go gs.readLoop(ctx)
	return gs
}

// ─── shared helpers ──────────────────────────────────────────────────────────

const (
	modelGPT4o  = "openai/gpt-4o"
	modelGPT55  = "openai/gpt-5.5"
	modelGPT54  = "openai/gpt-5.4"
	unknownGPT4 = "Unknown model: openai/gpt-4o"
)

// testGeneration is a hub-style wall-clock generation.
func testGeneration() int64 { return time.Now().UnixNano() }

type ackRecorder struct {
	mu   sync.Mutex
	acks []types.SessionModelAck
}

func (r *ackRecorder) record(ack types.SessionModelAck) {
	r.mu.Lock()
	r.acks = append(r.acks, ack)
	r.mu.Unlock()
}

func (r *ackRecorder) all() []types.SessionModelAck {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]types.SessionModelAck(nil), r.acks...)
}

func recordAcks(gs *gatewaySession) *ackRecorder {
	rec := &ackRecorder{}
	gs.setOnModelAck(rec.record)
	return rec
}

func requestModel(gs *gatewaySession, model string, gen int64) types.SessionModelAck {
	p := types.SessionModelPayload{RequestID: fmt.Sprintf("req-%d", gen), Generation: gen, StageID: "stage"}
	if model != "" {
		p.Model = &model
	}
	return gs.handleSessionModel(context.Background(), p)
}

func mustApply(t *testing.T, gs *gatewaySession, model string, gen int64) {
	t.Helper()
	if ack := requestModel(gs, model, gen); !ack.OK || ack.Status != types.SessionModelStatusApplied {
		t.Fatalf("session_model %q@%d ack = %+v, want ok applied", model, gen, ack)
	}
}

func persistedSessionFile() bridgeSessionFile {
	sessionFileMu.Lock()
	defer sessionFileMu.Unlock()
	return readBridgeSessionFileLocked()
}

func modelStateOf(gs *gatewaySession) (bridgeModelState, *modelProbe) {
	gs.modelMu.Lock()
	defer gs.modelMu.Unlock()
	var probe *modelProbe
	if gs.probe != nil {
		copied := *gs.probe
		probe = &copied
	}
	return bridgeModelState{Model: gs.desiredModel, Generation: gs.desiredGen, AppliedModel: gs.appliedModel,
		AppliedGeneration: gs.appliedGen, FellBackGeneration: gs.fellBackGen, FellBackClass: gs.fellBackClass}, probe
}

func assertPersistedModel(t *testing.T, want bridgeModelState) {
	t.Helper()
	if got := persistedSessionFile().bridgeModelState; got != want {
		t.Fatalf("persisted model state = %+v, want %+v", got, want)
	}
}

func assertPatch(t *testing.T, call gwCall, key, model string) {
	t.Helper()
	if call.Method != "sessions.patch" || call.param("key") != key {
		t.Fatalf("request = %s %v, want sessions.patch on %s", call.Method, call.Params, key)
	}
	got, isNull := call.patchModel()
	if model == "" && !isNull {
		t.Fatalf("patch model = %v, want explicit null", call.Params["model"])
	}
	if model != "" && got != model {
		t.Fatalf("patch model = %v, want %s", call.Params["model"], model)
	}
}

func setReady(gs *gatewaySession, ready bool) {
	gs.readyMu.Lock()
	gs.ready = ready
	gs.readyMu.Unlock()
}

func setSessionModelDeadline(t *testing.T, d time.Duration) {
	old := sessionModelDeadline
	sessionModelDeadline = d
	t.Cleanup(func() { sessionModelDeadline = old })
}

func sendAsync(gs *gatewaySession, message string) <-chan sendResult {
	out := make(chan sendResult, 1)
	go func() {
		reply, err := gs.SendMessage(context.Background(), message, "msg-1", nil, nil)
		out <- sendResult{reply, err}
	}()
	return out
}

type sendResult struct {
	reply string
	err   error
}

func awaitSend(t *testing.T, ch <-chan sendResult) sendResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("SendMessage did not return")
		return sendResult{}
	}
}

// ─── fake hub for runHubLoop ─────────────────────────────────────────────────

type hubPeer struct {
	conn   *websocket.Conn
	frames chan hubMsg
}

func (p *hubPeer) send(t *testing.T, typ string, payload interface{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, p.conn, hubMsg{Type: typ, Payload: mustJSON(payload)}); err != nil {
		t.Fatalf("hub write %s: %v", typ, err)
	}
}

// next returns the next frame of one of the given types, skipping others
// (activity, chunks, heartbeats).
func (p *hubPeer) next(t *testing.T, want ...string) hubMsg {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case msg, ok := <-p.frames:
			if !ok {
				t.Fatalf("hub connection closed while waiting for %v", want)
			}
			for _, typ := range want {
				if msg.Type == typ {
					return msg
				}
			}
		case <-timeout:
			t.Fatalf("hub did not receive %v", want)
		}
	}
}

// startHubLoop runs runHubLoop against a fake hub and returns the hub side of
// the connection once registered.
func startHubLoop(t *testing.T, gs *gatewaySession, queue *msgQueue) *hubPeer {
	t.Helper()
	peers := make(chan *hubPeer, 1)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		var registration hubMsg
		if err := wsjson.Read(r.Context(), conn, &registration); err != nil {
			return
		}
		if err := wsjson.Write(r.Context(), conn, hubMsg{Type: "registered"}); err != nil {
			return
		}
		peer := &hubPeer{conn: conn, frames: make(chan hubMsg, 256)}
		peers <- peer
		defer close(peer.frames)
		for {
			var msg hubMsg
			if err := wsjson.Read(context.Background(), conn, &msg); err != nil {
				return
			}
			peer.frames <- msg
		}
	}))
	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan error, 1)
	go func() {
		loopDone <- runHubLoop(ctx, "ws"+strings.TrimPrefix(hub.URL, "http"), "claw-test", "test-claw", "test-template", "tok", "",
			bridgeRegistration(false), nil, &gatewayClient{addr: "127.0.0.1:0"}, gs, newHTTPProxy(nil), queue, newMessageDeduper())
	}()
	var peer *hubPeer
	t.Cleanup(func() {
		cancel()
		if peer != nil {
			peer.conn.CloseNow()
		}
		select {
		case <-loopDone:
		case <-time.After(2 * time.Second):
			t.Error("runHubLoop did not stop after cancellation")
		}
		hub.Close()
	})
	select {
	case peer = <-peers:
	case err := <-loopDone:
		t.Fatalf("runHubLoop exited before registering: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("runHubLoop did not register")
	}
	return peer
}

func decodeAck(t *testing.T, msg hubMsg) types.SessionModelAck {
	t.Helper()
	var ack types.SessionModelAck
	if err := json.Unmarshal(msg.Payload, &ack); err != nil {
		t.Fatalf("decode session_model_ack: %v", err)
	}
	return ack
}

func hubModelPayload(model string, gen int64) types.SessionModelPayload {
	p := types.SessionModelPayload{RequestID: fmt.Sprintf("req-%d", gen), Generation: gen, StageID: "stage"}
	if model != "" {
		p.Model = &model
	}
	return p
}

// ─── T-B1.4 persistence ──────────────────────────────────────────────────────

func TestBridgeSessionFileBackwardCompatible(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path, err := bridgeSessionPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"sessionKey":"x"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := loadBridgeSession(); got != "x" {
		t.Fatalf("pre-Stage-B session key = %q, want x", got)
	}
	if got := loadBridgeModel(); got != (bridgeModelState{}) {
		t.Fatalf("pre-Stage-B model state = %+v, want zero (generation 0)", got)
	}

	gen := testGeneration()
	state := bridgeModelState{Model: modelGPT55, Generation: gen, AppliedModel: modelGPT54, AppliedGeneration: gen - 1,
		FellBackGeneration: gen - 2, FellBackClass: types.SessionModelErrorUnknownModel}
	saveBridgeModel(state)
	if got := loadBridgeSession(); got != "x" {
		t.Fatalf("saveBridgeModel lost the session key: %q", got)
	}
	saveBridgeSession("y")
	if got := loadBridgeModel(); got != state {
		t.Fatalf("saveBridgeSession lost the model state: %+v, want %+v", got, state)
	}
	if got := loadBridgeSession(); got != "y" {
		t.Fatalf("session key = %q, want y", got)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"sessionKey", "model", "generation", "applied_model", "applied_generation", "fell_back_generation", "fell_back_class"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("bridge-session.json lacks %q: %s", key, data)
		}
	}

	if err := os.WriteFile(path, []byte(`{"sessionKey": "z", "generation": `), 0600); err != nil {
		t.Fatal(err)
	}
	if got := loadBridgeSession(); got != "" {
		t.Fatalf("invalid file session key = %q, want empty", got)
	}
	if got := loadBridgeModel(); got != (bridgeModelState{}) {
		t.Fatalf("invalid file model state = %+v, want zero", got)
	}
	saveBridgeSession("z")
	if got := loadBridgeSession(); got != "z" {
		t.Fatalf("save over an invalid file: key = %q, want z", got)
	}
}

// T-B1.28
func TestBridgeClampsFutureGenerationOnLoad(t *testing.T) {
	future := time.Now().Add(25 * time.Hour).UnixNano()
	sane := testGeneration()
	for _, tc := range []struct {
		name  string
		state bridgeModelState
	}{
		{"desired", bridgeModelState{Model: modelGPT55, Generation: future, AppliedModel: modelGPT55, AppliedGeneration: sane}},
		{"applied", bridgeModelState{Model: modelGPT55, Generation: sane, AppliedModel: modelGPT55, AppliedGeneration: future}},
		{"fell back", bridgeModelState{Generation: sane, AppliedGeneration: sane, FellBackGeneration: future, FellBackClass: types.SessionModelErrorUnknownModel}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			saveBridgeModel(tc.state)
			if got := loadBridgeModel(); got != (bridgeModelState{}) {
				t.Fatalf("loaded = %+v, want the corrupt intent cleared", got)
			}

			fg := newFakeGateway(t)
			fg.on("sessions.create", gwStep{payload: map[string]string{"key": "session-1"}})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			gs, err := newGatewaySession(ctx, fg.client(t), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer gs.currentConn().CloseNow()
			fg.assertMethods(t, "sessions.create", "sessions.subscribe")
		})
	}

	t.Run("sane generation loads unchanged", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		state := bridgeModelState{Model: modelGPT55, Generation: sane, AppliedModel: modelGPT55, AppliedGeneration: sane,
			FellBackGeneration: sane - 1, FellBackClass: types.SessionModelErrorPatchRejected}
		saveBridgeModel(state)
		if got := loadBridgeModel(); got != state {
			t.Fatalf("loaded = %+v, want %+v", got, state)
		}
	})
}

// T-B1.29
func TestBridgeSessionFileConcurrentWriters(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path, err := bridgeSessionPath()
	if err != nil {
		t.Fatal(err)
	}
	const n = 1000
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range n {
			saveBridgeSession(fmt.Sprintf("key-%d", i))
		}
	}()
	go func() {
		defer wg.Done()
		for i := range n {
			saveBridgeModel(bridgeModelState{Model: fmt.Sprintf("m-%d", i), Generation: int64(i + 1),
				AppliedModel: fmt.Sprintf("m-%d", i), AppliedGeneration: int64(i + 1)})
		}
	}()
	writersDone := make(chan struct{})
	go func() { wg.Wait(); close(writersDone) }()

	// Readers never observe a torn file: writes are atomic (temp + rename).
	for reading := true; reading; {
		select {
		case <-writersDone:
			reading = false
		default:
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid(data) {
			t.Fatalf("reader saw invalid JSON: %q", data)
		}
	}

	final := persistedSessionFile()
	if final.SessionKey != fmt.Sprintf("key-%d", n-1) {
		t.Fatalf("final session key = %q, want key-%d", final.SessionKey, n-1)
	}
	want := bridgeModelState{Model: fmt.Sprintf("m-%d", n-1), Generation: n, AppliedModel: fmt.Sprintf("m-%d", n-1), AppliedGeneration: n}
	if final.bridgeModelState != want {
		t.Fatalf("final model state = %+v, want %+v", final.bridgeModelState, want)
	}
}

// ─── T-B1.5 – T-B1.9 handleSessionModel ──────────────────────────────────────

func TestHandleSessionModelPatchesCurrentSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	gs := fg.dial(t, "session-1")
	gen := testGeneration()

	ack := requestModel(gs, modelGPT55, gen)
	want := types.SessionModelAck{RequestID: fmt.Sprintf("req-%d", gen), Source: types.SessionModelSourceRequest, Generation: gen,
		OK: true, Status: types.SessionModelStatusApplied, Model: modelGPT55}
	if ack != want {
		t.Fatalf("ack = %+v, want %+v", ack, want)
	}
	fg.assertMethods(t, "sessions.patch")
	assertPatch(t, fg.recorded()[0], "session-1", modelGPT55)
	assertPersistedModel(t, bridgeModelState{Model: modelGPT55, Generation: gen, AppliedModel: modelGPT55, AppliedGeneration: gen})
	if _, probe := modelStateOf(gs); probe == nil || probe.gen != gen || probe.model != modelGPT55 {
		t.Fatalf("probe = %+v, want armed for %s@%d", probe, modelGPT55, gen)
	}
}

func TestHandleSessionModelResetSendsNull(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	gs := fg.dial(t, "session-1")
	gen := testGeneration()
	mustApply(t, gs, modelGPT55, gen)

	ack := requestModel(gs, "", gen+1)
	if !ack.OK || ack.Status != types.SessionModelStatusApplied || ack.Generation != gen+1 {
		t.Fatalf("reset ack = %+v", ack)
	}
	fg.assertMethods(t, "sessions.patch", "sessions.patch")
	assertPatch(t, fg.recorded()[1], "session-1", "")
	assertPersistedModel(t, bridgeModelState{Generation: gen + 1, AppliedGeneration: gen + 1})
	if _, probe := modelStateOf(gs); probe != nil {
		t.Fatalf("probe = %+v after a reset, want none (the default is never probed)", probe)
	}
}

// T-B1.6: the patch applies from the next turn; the running turn completes.
func TestHandleSessionModelPendingWhenTurnInFlight(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	release := make(chan struct{})
	fg.on("sessions.send", gwStep{holdTurn: release, reply: "first turn"})
	gs := fg.dial(t, "session-1")
	turn := sendAsync(gs, "work")
	fg.waitFor(t, "sessions.send", 1)

	gen := testGeneration()
	ack := requestModel(gs, modelGPT55, gen)
	if !ack.OK || ack.Status != types.SessionModelStatusPending {
		t.Fatalf("ack = %+v, want ok pending", ack)
	}
	close(release)
	if res := awaitSend(t, turn); res.err != nil || res.reply != "first turn" {
		t.Fatalf("in-flight turn = (%q, %v), want it completed", res.reply, res.err)
	}
	fg.assertMethods(t, "sessions.send", "sessions.patch")
	if _, probe := modelStateOf(gs); probe == nil || probe.gen != gen {
		t.Fatalf("probe = %+v, want still armed for the next turn", probe)
	}
}

// T-B1.7
func TestHandleSessionModelNotReadyKeepsIntentTransient(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	setSessionModelDeadline(t, 150*time.Millisecond)
	fg := newFakeGateway(t)
	gs := fg.dial(t, "session-1")
	setReady(gs, false)
	gen := testGeneration()

	ack := requestModel(gs, modelGPT55, gen)
	if ack.OK || !ack.Transient || ack.ErrorClass != "" || ack.Generation != gen {
		t.Fatalf("ack = %+v, want !ok transient", ack)
	}
	fg.assertMethods(t)
	assertPersistedModel(t, bridgeModelState{Model: modelGPT55, Generation: gen})
}

func TestHandleSessionModelNotReadyStaleLeavesIntent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	setSessionModelDeadline(t, 150*time.Millisecond)
	fg := newFakeGateway(t)
	gs := fg.dial(t, "session-1")
	setReady(gs, false)
	gen := testGeneration()
	persisted := bridgeModelState{Model: modelGPT55, Generation: gen}
	saveBridgeModel(persisted)
	gs.restoreModelState(persisted)

	ack := requestModel(gs, modelGPT54, gen-1)
	if !ack.OK || ack.Status != types.SessionModelStatusStale || ack.Generation != gen || ack.FellBack {
		t.Fatalf("ack = %+v, want ok stale carrying the persisted generation", ack)
	}
	fg.assertMethods(t)
	assertPersistedModel(t, persisted)
}

func TestHandleSessionModelNotReadyThenReadyPatches(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	setSessionModelDeadline(t, 5*time.Second)
	fg := newFakeGateway(t)
	gs := fg.dial(t, "session-1")
	setReady(gs, false)
	gen := testGeneration()

	done := make(chan types.SessionModelAck, 1)
	go func() { done <- requestModel(gs, modelGPT55, gen) }()
	setReady(gs, true)
	select {
	case ack := <-done:
		if !ack.OK || ack.Status != types.SessionModelStatusApplied {
			t.Fatalf("ack = %+v, want applied once the session became ready", ack)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handleSessionModel did not return")
	}
	fg.assertMethods(t, "sessions.patch")
	assertPersistedModel(t, bridgeModelState{Model: modelGPT55, Generation: gen, AppliedModel: modelGPT55, AppliedGeneration: gen})
}

// T-B1.8
func TestHandleSessionModelTransportErrorKeepsIntent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	gen := testGeneration()
	fg.on("sessions.patch", gwStep{}, gwStep{closeConn: true})
	gs := fg.dial(t, "session-1")
	mustApply(t, gs, modelGPT55, gen)

	ack := requestModel(gs, modelGPT54, gen+1)
	if ack.OK || !ack.Transient || ack.ErrorClass != "" || ack.Error == "" {
		t.Fatalf("ack = %+v, want !ok transient with the transport error", ack)
	}
	assertPersistedModel(t, bridgeModelState{Model: modelGPT54, Generation: gen + 1, AppliedModel: modelGPT55, AppliedGeneration: gen})
	if _, probe := modelStateOf(gs); probe != nil {
		t.Fatalf("probe = %+v, want cleared by the newer request", probe)
	}
}

func TestHandleSessionModelGatewayErrorRestoresApplied(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	gen := testGeneration()
	rejection := `model "openai/gpt-5.4" requires agent harness "codex" ` + strings.Repeat("é", 400)
	fg.on("sessions.patch", gwStep{}, gwStep{errCode: "invalid_request", errMsg: rejection})
	gs := fg.dial(t, "session-1")
	mustApply(t, gs, modelGPT55, gen)

	ack := requestModel(gs, modelGPT54, gen+1)
	if ack.OK || ack.Transient || ack.ErrorClass != types.SessionModelErrorPatchRejected || ack.FellBack {
		t.Fatalf("ack = %+v, want !ok patch_rejected, not transient", ack)
	}
	if utf8.RuneCountInString(ack.Error) != sessionModelErrorMaxRunes || !utf8.ValidString(ack.Error) || !strings.HasPrefix(rejection, ack.Error) {
		t.Fatalf("ack error = %d runes (valid %v), want the gateway text cut to %d runes", utf8.RuneCountInString(ack.Error), utf8.ValidString(ack.Error), sessionModelErrorMaxRunes)
	}
	applied := bridgeModelState{Model: modelGPT55, Generation: gen, AppliedModel: modelGPT55, AppliedGeneration: gen}
	assertPersistedModel(t, applied)
	if state, probe := modelStateOf(gs); state != applied || probe != nil {
		t.Fatalf("memory = %+v probe %+v, want the applied pair and no probe", state, probe)
	}
	fg.assertMethods(t, "sessions.patch", "sessions.patch")
}

// T-B1.9
func TestHandleSessionModelGenerations(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	gs := fg.dial(t, "session-1")
	gen := testGeneration()
	mustApply(t, gs, modelGPT55, gen)

	ack := requestModel(gs, modelGPT54, gen-1)
	if !ack.OK || ack.Status != types.SessionModelStatusStale || ack.Generation != gen || ack.FellBack {
		t.Fatalf("lower generation ack = %+v, want stale with the persisted generation %d", ack, gen)
	}
	fg.assertMethods(t, "sessions.patch")

	mustApply(t, gs, modelGPT55, gen) // equal: idempotent re-assert
	mustApply(t, gs, modelGPT54, gen+1)
	fg.assertMethods(t, "sessions.patch", "sessions.patch", "sessions.patch")
	assertPatch(t, fg.recorded()[2], "session-1", modelGPT54)
	assertPersistedModel(t, bridgeModelState{Model: modelGPT54, Generation: gen + 1, AppliedModel: modelGPT54, AppliedGeneration: gen + 1})
}

func TestHandleSessionModelConcurrentRequestsNeverOverlap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	const n = 12
	for range n {
		fg.on("sessions.patch", gwStep{delay: 3 * time.Millisecond})
	}
	gs := fg.dial(t, "session-1")
	base := testGeneration()
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			requestModel(gs, fmt.Sprintf("openai/model-%d", i), base+int64(i))
		}(i)
	}
	wg.Wait()
	fg.mu.Lock()
	maxPatch := fg.maxPatch
	fg.mu.Unlock()
	if maxPatch != 1 {
		t.Fatalf("%d sessions.patch requests overlapped at the gateway, want 1", maxPatch)
	}
	last := fmt.Sprintf("openai/model-%d", n-1)
	assertPersistedModel(t, bridgeModelState{Model: last, Generation: base + n - 1, AppliedModel: last, AppliedGeneration: base + n - 1})
}

// T-B1.27
func TestSessionModelAtOrBelowFellBackGenerationIsStale(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	fg.on("sessions.send", gwStep{turnError: unknownGPT4})
	gs := fg.dial(t, "session-1")
	recordAcks(gs)
	gen := testGeneration()
	mustApply(t, gs, modelGPT4o, gen)
	if _, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, nil); err != nil {
		t.Fatalf("fallback turn: %v", err)
	}
	fellBack := bridgeModelState{Generation: gen, AppliedGeneration: gen, FellBackGeneration: gen, FellBackClass: types.SessionModelErrorUnknownModel}
	assertPersistedModel(t, fellBack)
	patches := len(fg.callsOf("sessions.patch"))

	for _, tc := range []struct {
		model string
		gen   int64
	}{{modelGPT4o, gen}, {modelGPT55, gen - 1}} {
		ack := requestModel(gs, tc.model, tc.gen)
		if !ack.OK || ack.Status != types.SessionModelStatusStale || !ack.FellBack ||
			ack.ErrorClass != types.SessionModelErrorUnknownModel || ack.Generation != gen {
			t.Fatalf("%s@%d ack = %+v, want ok stale fell_back unknown_model", tc.model, tc.gen, ack)
		}
	}
	if got := len(fg.callsOf("sessions.patch")); got != patches {
		t.Fatalf("a re-sent failed intent was patched (%d patches, want %d)", got, patches)
	}
	assertPersistedModel(t, fellBack)

	t.Run("survives a bridge restart", func(t *testing.T) {
		if got := loadBridgeModel(); got != fellBack {
			t.Fatalf("reloaded = %+v, want %+v", got, fellBack)
		}
		fg2 := newFakeGateway(t)
		restarted := fg2.dial(t, "session-1")
		restarted.restoreModelState(loadBridgeModel())
		ack := requestModel(restarted, modelGPT4o, gen)
		if !ack.OK || ack.Status != types.SessionModelStatusStale || !ack.FellBack || ack.ErrorClass != types.SessionModelErrorUnknownModel {
			t.Fatalf("after restart ack = %+v, want ok stale fell_back", ack)
		}
		fg2.assertMethods(t)
	})

	t.Run("null at the fallback generation and newer requests apply", func(t *testing.T) {
		mustApply(t, gs, "", gen)
		mustApply(t, gs, modelGPT55, gen+1)
		calls := fg.callsOf("sessions.patch")
		if len(calls) != patches+2 {
			t.Fatalf("patches = %d, want %d", len(calls), patches+2)
		}
		assertPatch(t, calls[patches], "session-1", "")
		assertPatch(t, calls[patches+1], "session-1", modelGPT55)
	})

	t.Run("plain stale carries no fallback", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		fg3 := newFakeGateway(t)
		other := fg3.dial(t, "session-9")
		mustApply(t, other, modelGPT55, gen)
		ack := requestModel(other, modelGPT54, gen-1)
		if ack.Status != types.SessionModelStatusStale || ack.FellBack || ack.ErrorClass != "" {
			t.Fatalf("ack = %+v, want plain stale", ack)
		}
	})
}

// ─── T-B1.12 – T-B1.15 re-apply on session creation ──────────────────────────

func TestInitSessionRestoreReappliesModel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model string
	}{{"stage model", modelGPT55}, {"persisted reset patches null", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			gen := testGeneration()
			saveBridgeSession("session-1")
			saveBridgeModel(bridgeModelState{Model: tc.model, Generation: gen, AppliedModel: tc.model, AppliedGeneration: gen})
			fg := newFakeGateway(t)
			queue := &msgQueue{}
			client := fg.client(t)
			client.onModelAck = sessionModelAckWriter(queue, nil)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			gs, err := newGatewaySession(ctx, client, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer gs.currentConn().CloseNow()
			fg.assertMethods(t, "sessions.get", "sessions.patch", "sessions.subscribe")
			assertPatch(t, fg.recorded()[1], "session-1", tc.model)
			if !gs.IsReady() {
				t.Fatal("session not ready after a successful re-apply")
			}
			assertQueuedAcks(t, queue, types.SessionModelAck{Source: types.SessionModelSourceReapply, Generation: gen,
				OK: true, Status: types.SessionModelStatusReapplied})
		})
	}
}

func TestInitSessionCreateReappliesModel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gen := testGeneration()
	saveBridgeModel(bridgeModelState{Model: modelGPT55, Generation: gen})
	fg := newFakeGateway(t)
	fg.on("sessions.create", gwStep{payload: map[string]string{"key": "session-new"}})
	queue := &msgQueue{}
	client := fg.client(t)
	client.onModelAck = sessionModelAckWriter(queue, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gs, err := newGatewaySession(ctx, client, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer gs.currentConn().CloseNow()
	fg.assertMethods(t, "sessions.create", "sessions.patch", "sessions.subscribe")
	assertPatch(t, fg.recorded()[1], "session-new", modelGPT55)
	assertPersistedModel(t, bridgeModelState{Model: modelGPT55, Generation: gen, AppliedModel: modelGPT55, AppliedGeneration: gen})
	if _, probe := modelStateOf(gs); probe == nil || probe.gen != gen {
		t.Fatalf("probe = %+v, want armed by the re-applied stage model", probe)
	}
	assertQueuedAcks(t, queue, types.SessionModelAck{Source: types.SessionModelSourceReapply, Generation: gen,
		OK: true, Status: types.SessionModelStatusReapplied})
}

func assertQueuedAcks(t *testing.T, queue *msgQueue, want ...types.SessionModelAck) {
	t.Helper()
	entries := queue.drain()
	if len(entries) != len(want) {
		t.Fatalf("queued entries = %d (%+v), want %d acks", len(entries), entries, len(want))
	}
	for i, entry := range entries {
		if entry.kind != queuedControl || entry.control.Type != "session_model_ack" {
			t.Fatalf("queued entry %d = %+v, want a control session_model_ack", i, entry)
		}
		if got := decodeAck(t, entry.control); got != want[i] {
			t.Fatalf("queued ack %d = %+v, want %+v", i, got, want[i])
		}
	}
}

// reapplySite drives one session creation or restore site against fg and
// returns the session; the persisted model state is already on disk.
type reapplySite struct {
	name    string
	methods []string
	key     string
	run     func(t *testing.T, fg *fakeGateway, acks *ackRecorder) *gatewaySession
}

func newSiteSession(fg *fakeGateway, t *testing.T, acks *ackRecorder, key string) *gatewaySession {
	gs := &gatewaySession{client: fg.client(t), sessionKey: key, pending: make(map[string]chan gwFrame)}
	gs.restoreModelState(loadBridgeModel())
	gs.setOnModelAck(acks.record)
	return gs
}

func reapplySites() []reapplySite {
	initSite := func(key string) func(t *testing.T, fg *fakeGateway, acks *ackRecorder) *gatewaySession {
		return func(t *testing.T, fg *fakeGateway, acks *ackRecorder) *gatewaySession {
			if key != "" {
				saveBridgeSession(key)
			}
			client := fg.client(t)
			client.onModelAck = acks.record
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			gs, err := newGatewaySession(ctx, client, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { gs.currentConn().CloseNow() })
			return gs
		}
	}
	return []reapplySite{
		{name: "initSession restore", key: "session-1", methods: []string{"sessions.get", "sessions.patch", "sessions.patch", "sessions.subscribe"},
			run: initSite("session-1")},
		{name: "initSession create", key: "created-1", methods: []string{"sessions.create", "sessions.patch", "sessions.patch", "sessions.subscribe"},
			run: initSite("")},
		{name: "createFreshSessionOnConn", key: "created-1",
			methods: []string{"sessions.subscribe", "sessions.create", "sessions.patch", "sessions.patch", "sessions.subscribe"},
			run: func(t *testing.T, fg *fakeGateway, acks *ackRecorder) *gatewaySession {
				fg.on("sessions.subscribe", gwStep{errCode: "not_found", errMsg: "session not found"})
				gs := newSiteSession(fg, t, acks, "session-1")
				if _, replaced, _, err := gs.reconnectGateway(context.Background(), nil); err != nil || !replaced {
					t.Fatalf("reconnectGateway replaced=%v err=%v", replaced, err)
				}
				t.Cleanup(func() { gs.currentConn().CloseNow() })
				return gs
			}},
		{name: "reconnectGateway same key", key: "session-1", methods: []string{"sessions.subscribe", "sessions.patch", "sessions.patch"},
			run: func(t *testing.T, fg *fakeGateway, acks *ackRecorder) *gatewaySession {
				gs := newSiteSession(fg, t, acks, "session-1")
				gs.ready = true
				if reconnected, replaced, _, err := gs.reconnectGateway(context.Background(), nil); err != nil || !reconnected || replaced {
					t.Fatalf("reconnectGateway reconnected=%v replaced=%v err=%v", reconnected, replaced, err)
				}
				t.Cleanup(func() { gs.currentConn().CloseNow() })
				return gs
			}},
		{name: "createFreshSession", key: "created-1",
			methods: []string{"sessions.send", "sessions.create", "sessions.patch", "sessions.patch", "sessions.subscribe", "sessions.send"},
			run: func(t *testing.T, fg *fakeGateway, acks *ackRecorder) *gatewaySession {
				fg.on("sessions.send", gwStep{errCode: "context_overflow", errMsg: "context overflow"}, gwStep{reply: "fresh"})
				gs := fg.dial(t, "session-1")
				gs.restoreModelState(loadBridgeModel())
				gs.setOnModelAck(acks.record)
				reply, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, nil)
				if err != nil || reply != "fresh" {
					t.Fatalf("SendMessage = (%q, %v), want the retried turn's reply", reply, err)
				}
				return gs
			}},
	}
}

// T-B1.13: the re-apply runs on the connection being set up, before it is
// installed, and before the fresh session is marked ready.
func TestCreateFreshSessionOnConnReappliesModel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gen := testGeneration()
	saveBridgeModel(bridgeModelState{Model: modelGPT55, Generation: gen})
	fg := newFakeGateway(t)
	fg.on("sessions.subscribe", gwStep{errCode: "not_found", errMsg: "session not found"})
	acks := &ackRecorder{}
	gs := newSiteSession(fg, t, acks, "session-1")
	var installedAtPatch, readyAtPatch bool
	fg.setHook(func(call gwCall) {
		if call.Method == "sessions.patch" {
			installedAtPatch, readyAtPatch = gs.currentConn() != nil, gs.IsReady()
		}
	})
	if _, replaced, _, err := gs.reconnectGateway(context.Background(), nil); err != nil || !replaced {
		t.Fatalf("reconnectGateway replaced=%v err=%v", replaced, err)
	}
	defer gs.currentConn().CloseNow()
	fg.assertMethods(t, "sessions.subscribe", "sessions.create", "sessions.patch", "sessions.subscribe")
	assertPatch(t, fg.recorded()[2], "created-1", modelGPT55)
	if installedAtPatch || readyAtPatch {
		t.Fatalf("at patch time installed=%v ready=%v, want neither", installedAtPatch, readyAtPatch)
	}
	if !gs.IsReady() {
		t.Fatal("fresh session not ready")
	}
	if got := acks.all(); len(got) != 1 || !got[0].OK || got[0].Status != types.SessionModelStatusReapplied || got[0].Generation != gen {
		t.Fatalf("acks = %+v, want one reapplied", got)
	}
}

func TestReconnectGatewayReappliesBeforeInstall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gen := testGeneration()
	saveBridgeModel(bridgeModelState{Model: modelGPT55, Generation: gen, AppliedModel: modelGPT55, AppliedGeneration: gen})
	fg := newFakeGateway(t)
	acks := &ackRecorder{}
	gs := newSiteSession(fg, t, acks, "session-1")
	var installedAtPatch bool
	fg.setHook(func(call gwCall) {
		if call.Method == "sessions.patch" {
			installedAtPatch = gs.currentConn() != nil
		}
	})
	if reconnected, replaced, _, err := gs.reconnectGateway(context.Background(), nil); err != nil || !reconnected || replaced {
		t.Fatalf("reconnectGateway reconnected=%v replaced=%v err=%v", reconnected, replaced, err)
	}
	defer gs.currentConn().CloseNow()
	fg.assertMethods(t, "sessions.subscribe", "sessions.patch")
	assertPatch(t, fg.recorded()[1], "session-1", modelGPT55)
	if installedAtPatch {
		t.Fatal("re-apply ran after the new connection was installed")
	}
	if got := acks.all(); len(got) != 1 || got[0].Status != types.SessionModelStatusReapplied {
		t.Fatalf("acks = %+v, want one reapplied", got)
	}
}

// A session_model read while a reconnect re-applies the older intent must not
// patch the dying connection: it waits for the new connection, so the session
// that serves turns ends on the newest intent.
func TestSessionModelDuringReconnectReapplyKeepsNewestIntent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gen := testGeneration()
	saveBridgeModel(bridgeModelState{Model: modelGPT55, Generation: gen, AppliedModel: modelGPT55, AppliedGeneration: gen})
	fg := newFakeGateway(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	oldConn, _, err := websocket.Dial(ctx, fg.wsURL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	oldConn.CloseNow()

	reapplied, releaseInstall := make(chan struct{}), make(chan struct{})
	gs := newSiteSession(fg, t, &ackRecorder{}, "session-1")
	gs.conn, gs.ready = oldConn, true
	gs.setOnModelAck(func(ack types.SessionModelAck) {
		if ack.Source == types.SessionModelSourceReapply {
			close(reapplied)
			<-releaseInstall
		}
	})
	reconnectDone := make(chan error, 1)
	go func() {
		reconnected, _, _, err := gs.reconnectGateway(ctx, nil)
		if err == nil && !reconnected {
			err = errors.New("reconnectGateway did not install a connection")
		}
		reconnectDone <- err
	}()
	<-reapplied

	reqDone := make(chan types.SessionModelAck, 1)
	go func() { reqDone <- requestModel(gs, modelGPT54, gen+1) }()
	// A request that does not wait for the reconnect answers right away
	// against the closed connection; give it the chance to.
	var ack types.SessionModelAck
	answered := false
	select {
	case ack = <-reqDone:
		answered = true
	case <-time.After(300 * time.Millisecond):
	}
	close(releaseInstall)
	if err := <-reconnectDone; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gs.currentConn().CloseNow() })
	go gs.readLoop(ctx)
	if !answered {
		select {
		case ack = <-reqDone:
		case <-time.After(5 * time.Second):
			t.Fatal("session_model request did not finish after the reconnect")
		}
	}

	if !ack.OK || ack.Status != types.SessionModelStatusApplied || ack.Generation != gen+1 {
		t.Fatalf("ack = %+v, want ok applied for generation %d", ack, gen+1)
	}
	want := bridgeModelState{Model: modelGPT54, Generation: gen + 1, AppliedModel: modelGPT54, AppliedGeneration: gen + 1}
	if state, _ := modelStateOf(gs); state != want {
		t.Fatalf("memory = %+v, want %+v", state, want)
	}
	patches := fg.callsOf("sessions.patch")
	assertPatch(t, patches[len(patches)-1], "session-1", modelGPT54)
}

func TestCreateFreshSessionReappliesModel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gen := testGeneration()
	saveBridgeModel(bridgeModelState{Model: modelGPT55, Generation: gen, AppliedModel: modelGPT55, AppliedGeneration: gen})
	fg := newFakeGateway(t)
	fg.on("sessions.send", gwStep{errCode: "context_overflow", errMsg: "context overflow"}, gwStep{reply: "fresh"})
	fg.on("sessions.create", gwStep{payload: map[string]string{"key": "session-2"}})
	gs := fg.dial(t, "session-1")
	setReady(gs, false)
	gs.restoreModelState(loadBridgeModel())
	acks := recordAcks(gs)
	readyAtPatch := true
	fg.setHook(func(call gwCall) {
		if call.Method == "sessions.patch" {
			readyAtPatch = gs.IsReady()
		}
	})

	reply, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, nil)
	if err != nil || reply != "fresh" {
		t.Fatalf("SendMessage = (%q, %v)", reply, err)
	}
	fg.assertMethods(t, "sessions.send", "sessions.create", "sessions.patch", "sessions.subscribe", "sessions.send")
	calls := fg.recorded()
	assertPatch(t, calls[2], "session-2", modelGPT55)
	if calls[4].param("key") != "session-2" {
		t.Fatalf("retried turn key = %q, want session-2", calls[4].param("key"))
	}
	if readyAtPatch || !gs.IsReady() {
		t.Fatalf("ready at patch = %v, after = %v; want the patch before setReady", readyAtPatch, gs.IsReady())
	}
	if got := acks.all(); len(got) != 1 || got[0].Status != types.SessionModelStatusReapplied {
		t.Fatalf("acks = %+v, want one reapplied", got)
	}
}

// T-B1.14
func TestReapplyRejectedFallsBackToDefault(t *testing.T) {
	for _, site := range reapplySites() {
		t.Run(site.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			gen := testGeneration()
			saveBridgeModel(bridgeModelState{Model: modelGPT4o, Generation: gen, AppliedModel: modelGPT4o, AppliedGeneration: gen})
			fg := newFakeGateway(t)
			fg.on("sessions.patch", gwStep{errCode: "invalid_request", errMsg: "invalid model: openai/gpt-4o"})
			acks := &ackRecorder{}

			gs := site.run(t, fg, acks)
			fg.assertMethods(t, site.methods...)
			patches := fg.callsOf("sessions.patch")
			assertPatch(t, patches[0], site.key, modelGPT4o)
			assertPatch(t, patches[1], site.key, "")

			fellBack := bridgeModelState{Generation: gen, AppliedGeneration: gen, FellBackGeneration: gen, FellBackClass: types.SessionModelErrorPatchRejected}
			assertPersistedModel(t, fellBack)
			if state, probe := modelStateOf(gs); state != fellBack || probe != nil {
				t.Fatalf("memory = %+v probe %+v, want %+v and no probe", state, probe, fellBack)
			}
			want := types.SessionModelAck{Source: types.SessionModelSourceReapply, Generation: gen, Status: types.SessionModelStatusFellBack,
				FellBack: true, ErrorClass: types.SessionModelErrorPatchRejected, Model: modelGPT4o, Error: "invalid model: openai/gpt-4o"}
			if got := acks.all(); len(got) != 1 || got[0] != want {
				t.Fatalf("acks = %+v, want [%+v]", got, want)
			}
			if !gs.IsReady() {
				t.Fatal("a rejected re-apply blocked the session")
			}
		})
	}
}

// T-B1.15 (02 §8.4: a transport error sends no ack).
func TestReapplyTransportErrorKeepsIntent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gen := testGeneration()
	intent := bridgeModelState{Model: modelGPT55, Generation: gen, AppliedModel: modelGPT54, AppliedGeneration: gen - 1}
	saveBridgeModel(intent)
	fg := newFakeGateway(t)
	fg.on("sessions.patch", gwStep{closeConn: true})
	acks := &ackRecorder{}
	gs := newSiteSession(fg, t, acks, "session-1")

	_, _, _, _ = gs.reconnectGateway(context.Background(), nil)
	fg.assertMethods(t, "sessions.subscribe", "sessions.patch")
	if got := acks.all(); len(got) != 0 {
		t.Fatalf("acks = %+v, want none for a transport error", got)
	}
	assertPersistedModel(t, intent)
	if state, _ := modelStateOf(gs); state != intent {
		t.Fatalf("memory = %+v, want the intent kept %+v", state, intent)
	}

	// The next session event retries it.
	if reconnected, _, _, err := gs.reconnectGateway(context.Background(), nil); err != nil || !reconnected {
		t.Fatalf("second reconnect reconnected=%v err=%v", reconnected, err)
	}
	defer gs.currentConn().CloseNow()
	fg.assertMethods(t, "sessions.subscribe", "sessions.patch", "sessions.subscribe", "sessions.patch")
	assertPatch(t, fg.recorded()[3], "session-1", modelGPT55)
	assertPersistedModel(t, bridgeModelState{Model: modelGPT55, Generation: gen, AppliedModel: modelGPT55, AppliedGeneration: gen})
	if got := acks.all(); len(got) != 1 || !got[0].OK || got[0].Status != types.SessionModelStatusReapplied || got[0].Generation != gen {
		t.Fatalf("acks = %+v, want one reapplied after the retry", got)
	}
}

func TestReapplyRejectedNullKeepsIntentWithoutAck(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gen := testGeneration()
	intent := bridgeModelState{Generation: gen, AppliedModel: modelGPT55, AppliedGeneration: gen - 1}
	saveBridgeModel(intent)
	fg := newFakeGateway(t)
	fg.on("sessions.patch", gwStep{errCode: "invalid_request", errMsg: "patch failed"})
	acks := &ackRecorder{}
	gs := newSiteSession(fg, t, acks, "session-1")
	if reconnected, _, _, err := gs.reconnectGateway(context.Background(), nil); err != nil || !reconnected {
		t.Fatalf("reconnect reconnected=%v err=%v", reconnected, err)
	}
	defer gs.currentConn().CloseNow()
	fg.assertMethods(t, "sessions.subscribe", "sessions.patch")
	assertPatch(t, fg.recorded()[1], "session-1", "")
	if got := acks.all(); len(got) != 0 {
		t.Fatalf("acks = %+v, want none", got)
	}
	assertPersistedModel(t, intent)
	if state, _ := modelStateOf(gs); state != intent {
		t.Fatalf("memory = %+v, want %+v", state, intent)
	}
}

func TestFreshSessionWithoutGenerationSendsNoPatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		file    string
		methods []string
	}{
		{"create", "", []string{"sessions.create", "sessions.subscribe"}},
		{"restore pre-Stage-B file", `{"sessionKey":"session-1"}`, []string{"sessions.get", "sessions.subscribe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			if tc.file != "" {
				path, err := bridgeSessionPath()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tc.file), 0600); err != nil {
					t.Fatal(err)
				}
			}
			fg := newFakeGateway(t)
			acks := &ackRecorder{}
			client := fg.client(t)
			client.onModelAck = acks.record
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			gs, err := newGatewaySession(ctx, client, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer gs.currentConn().CloseNow()
			fg.assertMethods(t, tc.methods...)
			if got := acks.all(); len(got) != 0 {
				t.Fatalf("acks = %+v, want none", got)
			}
		})
	}
}

// ─── T-B1.16 – T-B1.22 turn fallback ─────────────────────────────────────────

// armedSession returns a session whose stage model modelGPT4o was applied at
// the returned generation, so the next turn is the probe.
func armedSession(t *testing.T, fg *fakeGateway) (*gatewaySession, *ackRecorder, int64) {
	t.Helper()
	gs := fg.dial(t, "session-1")
	acks := recordAcks(gs)
	gen := testGeneration()
	mustApply(t, gs, modelGPT4o, gen)
	return gs, acks, gen
}

// The probed turn fails with a model error and the gateway connection drops
// right after: the reset must wait for the reconnect, which re-applies the
// stage model on the new connection, and then reset that session to default.
func TestTurnFallbackDuringReconnectResetsNewSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	fg.on("sessions.send", gwStep{turnError: unknownGPT4, closeAfterError: true}, gwStep{reply: "fresh"})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, fg.wsURL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	gs := &gatewaySession{client: fg.client(t), sessionKey: "session-1", ready: true, conn: conn, pending: make(map[string]chan gwFrame)}
	t.Cleanup(func() { gs.currentConn().CloseNow() })
	go gs.readLoop(ctx)
	gen := testGeneration()
	mustApply(t, gs, modelGPT4o, gen)

	reapplied, releaseInstall := make(chan struct{}), make(chan struct{})
	turnAcks := make(chan types.SessionModelAck, 4)
	gs.setOnModelAck(func(ack types.SessionModelAck) {
		switch ack.Source {
		case types.SessionModelSourceReapply:
			close(reapplied)
			<-releaseInstall
		case types.SessionModelSourceTurn:
			turnAcks <- ack
		}
	})
	sendDone := make(chan sendResult, 1)
	go func() {
		// The turn result is held until the reconnect is re-applying.
		reply, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, func(a agentActivity) {
			if a.Kind == "session_error" {
				<-reapplied
			}
		})
		sendDone <- sendResult{reply, err}
	}()
	<-reapplied
	// A reset that does not wait for the reconnect fails right away on the
	// dropped connection; give it the chance to.
	var ack types.SessionModelAck
	acked := false
	select {
	case ack = <-turnAcks:
		acked = true
	case <-time.After(300 * time.Millisecond):
	}
	close(releaseInstall)
	res := awaitSend(t, sendDone)
	if !acked {
		select {
		case ack = <-turnAcks:
		case <-time.After(5 * time.Second):
			t.Fatal("no turn fallback ack")
		}
	}

	if !ack.OK || !ack.FellBack || ack.Status != types.SessionModelStatusFellBack || ack.Generation != gen {
		t.Fatalf("turn ack = %+v, want ok fell_back for generation %d", ack, gen)
	}
	if res.err != nil || res.reply != "fresh" {
		t.Fatalf("SendMessage = (%q, %v), want the turn re-run on the default model", res.reply, res.err)
	}
	want := bridgeModelState{Generation: gen, AppliedGeneration: gen, FellBackGeneration: gen, FellBackClass: types.SessionModelErrorUnknownModel}
	if state, probe := modelStateOf(gs); state != want || probe != nil {
		t.Fatalf("memory = %+v probe %+v, want %+v and no probe", state, probe, want)
	}
	patches := fg.callsOf("sessions.patch")
	assertPatch(t, patches[len(patches)-2], "session-1", modelGPT4o)
	assertPatch(t, patches[len(patches)-1], "session-1", "")
}

func TestSendMessageTurnFallbackRetriesOnce(t *testing.T) {
	for _, tc := range []struct {
		text, class string
	}{
		{unknownGPT4, types.SessionModelErrorUnknownModel},
		{"The selected model was not found by the provider. Check the model id or choose a different model.", types.SessionModelErrorModelNotFound},
		{`No API key found for provider "openai". | missing-provider-auth`, types.SessionModelErrorMissingAuth},
		{"provider returned HTTP 401", types.SessionModelErrorAuthFailed},
	} {
		t.Run(tc.class, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			fg := newFakeGateway(t)
			fg.on("sessions.send", gwStep{turnError: tc.text}, gwStep{reply: "retry reply"})
			gs, acks, gen := armedSession(t, fg)

			var chunks []string
			reply, err := gs.SendMessage(context.Background(), "do the work", "msg-1", func(c string) { chunks = append(chunks, c) }, nil)
			if err != nil || reply != "retry reply" {
				t.Fatalf("SendMessage = (%q, %v), want the retry's reply", reply, err)
			}
			if !reflect.DeepEqual(chunks, []string{"retry reply"}) {
				t.Fatalf("chunks = %v, want only the retry's output", chunks)
			}
			fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.patch", "sessions.send")
			calls := fg.recorded()
			assertPatch(t, calls[2], "session-1", "")
			for _, send := range []gwCall{calls[1], calls[3]} {
				if send.param("message") != "do the work" || send.param("key") != "session-1" {
					t.Fatalf("send params = %v, want the same message on session-1", send.Params)
				}
			}
			want := types.SessionModelAck{Source: types.SessionModelSourceTurn, Generation: gen, OK: true, Status: types.SessionModelStatusFellBack,
				FellBack: true, ErrorClass: tc.class, Model: modelGPT4o, Error: tc.text}
			if got := acks.all(); len(got) != 1 || got[0] != want {
				t.Fatalf("acks = %+v, want [%+v]", got, want)
			}
			assertPersistedModel(t, bridgeModelState{Generation: gen, AppliedGeneration: gen, FellBackGeneration: gen, FellBackClass: tc.class})
			if _, probe := modelStateOf(gs); probe != nil {
				t.Fatalf("probe = %+v, want consumed", probe)
			}
		})
	}
}

// 02 AD-3: a probed turn that already streamed output falls back but is not
// re-run.
func TestSendMessageFallbackDoesNotReplayStreamedTurn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	fg.on("sessions.send", gwStep{streamed: "partial", turnError: unknownGPT4})
	gs, acks, gen := armedSession(t, fg)

	_, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, nil)
	if err == nil || err.Error() != unknownGPT4 {
		t.Fatalf("SendMessage error = %v, want the original error", err)
	}
	fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.patch")
	if got := acks.all(); len(got) != 1 || !got[0].OK || !got[0].FellBack {
		t.Fatalf("acks = %+v, want one ok fell_back", got)
	}
	assertPersistedModel(t, bridgeModelState{Generation: gen, AppliedGeneration: gen, FellBackGeneration: gen, FellBackClass: types.SessionModelErrorUnknownModel})
}

func TestSendMessageProbeArmedOnlyForTurnsStartedAfterPatch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	release := make(chan struct{})
	fg.on("sessions.send", gwStep{holdTurn: release, turnError: unknownGPT4}, gwStep{turnError: unknownGPT4}, gwStep{reply: "ok"})
	gs := fg.dial(t, "session-1")
	acks := recordAcks(gs)

	t1 := sendAsync(gs, "first")
	fg.waitFor(t, "sessions.send", 1)
	gen := testGeneration()
	if ack := requestModel(gs, modelGPT4o, gen); ack.Status != types.SessionModelStatusPending {
		t.Fatalf("ack = %+v, want pending", ack)
	}
	close(release)
	if res := awaitSend(t, t1); res.err == nil || res.err.Error() != unknownGPT4 {
		t.Fatalf("T1 error = %v, want the original error", res.err)
	}
	fg.assertMethods(t, "sessions.send", "sessions.patch")
	if got := acks.all(); len(got) != 0 {
		t.Fatalf("acks after T1 = %+v, want none", got)
	}

	reply, err := gs.SendMessage(context.Background(), "second", "msg-2", nil, nil)
	if err != nil || reply != "ok" {
		t.Fatalf("T2 = (%q, %v), want the retry's reply", reply, err)
	}
	fg.assertMethods(t, "sessions.send", "sessions.patch", "sessions.send", "sessions.patch", "sessions.send")
	if got := acks.all(); len(got) != 1 || got[0].Source != types.SessionModelSourceTurn || got[0].Generation != gen {
		t.Fatalf("acks = %+v, want one turn ack for generation %d", got, gen)
	}
}

func TestSendMessageProbeClearedAfterFirstTurn(t *testing.T) {
	t.Run("successful probe turn", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		fg := newFakeGateway(t)
		fg.on("sessions.send", gwStep{reply: "fine"}, gwStep{turnError: unknownGPT4})
		gs, acks, gen := armedSession(t, fg)
		if _, err := gs.SendMessage(context.Background(), "one", "msg-1", nil, nil); err != nil {
			t.Fatal(err)
		}
		_, err := gs.SendMessage(context.Background(), "two", "msg-2", nil, nil)
		if err == nil || err.Error() != unknownGPT4 {
			t.Fatalf("later turn error = %v, want it returned unchanged", err)
		}
		fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.send")
		if got := acks.all(); len(got) != 0 {
			t.Fatalf("acks = %+v, want none", got)
		}
		assertPersistedModel(t, bridgeModelState{Model: modelGPT4o, Generation: gen, AppliedModel: modelGPT4o, AppliedGeneration: gen})
	})

	t.Run("later session_model", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		fg := newFakeGateway(t)
		fg.on("sessions.send", gwStep{turnError: unknownGPT4})
		gs, acks, gen := armedSession(t, fg)
		mustApply(t, gs, "", gen+1)
		_, err := gs.SendMessage(context.Background(), "one", "msg-1", nil, nil)
		if err == nil || err.Error() != unknownGPT4 {
			t.Fatalf("turn error = %v, want it returned unchanged", err)
		}
		fg.assertMethods(t, "sessions.patch", "sessions.patch", "sessions.send")
		if got := acks.all(); len(got) != 0 {
			t.Fatalf("acks = %+v, want none", got)
		}
	})
}

func TestSendMessageNoFallbackOnUnclassifiedError(t *testing.T) {
	usageLimit := "LLM request rejected: You have reached your specified API usage limits. You will regain access on 2026-09-01 at 00:00 UTC."
	for _, text := range []string{
		usageLimit,
		usageLimit + " " + unknownGPT4,
		"HTTP 429 Too Many Requests",
		"502 Bad Gateway",
		"503 Service Unavailable",
		"timeout",
		"Connection error.",
		"ECONNREFUSED",
		"OpenAI returned a billing error",
	} {
		t.Run(text, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			fg := newFakeGateway(t)
			fg.on("sessions.send", gwStep{turnError: text})
			gs, acks, _ := armedSession(t, fg)
			_, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, nil)
			if err == nil || err.Error() != text {
				t.Fatalf("error = %v, want %q unchanged", err, text)
			}
			fg.assertMethods(t, "sessions.patch", "sessions.send")
			if got := acks.all(); len(got) != 0 {
				t.Fatalf("acks = %+v, want none", got)
			}
			if _, probe := modelStateOf(gs); probe != nil {
				t.Fatalf("probe = %+v, want cleared by the probe turn", probe)
			}
		})
	}

	t.Run("gateway disconnect", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		fg := newFakeGateway(t)
		fg.on("sessions.send", gwStep{closeAfterAccept: true})
		gs, acks, _ := armedSession(t, fg)
		_, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "gateway disconnected") {
			t.Fatalf("error = %v, want the disconnect", err)
		}
		fg.assertMethods(t, "sessions.patch", "sessions.send")
		if got := acks.all(); len(got) != 0 {
			t.Fatalf("acks = %+v, want none", got)
		}
		if _, probe := modelStateOf(gs); probe != nil {
			t.Fatalf("probe = %+v, want cleared", probe)
		}
	})
}

func TestSendMessageRetryFailureIsNotRetriedAgain(t *testing.T) {
	for _, retryErr := range []string{unknownGPT4, "HTTP 500"} {
		t.Run(retryErr, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			fg := newFakeGateway(t)
			fg.on("sessions.send", gwStep{turnError: unknownGPT4}, gwStep{turnError: retryErr}, gwStep{reply: "never"})
			gs, acks, _ := armedSession(t, fg)
			_, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, nil)
			if err == nil || err.Error() != retryErr {
				t.Fatalf("error = %v, want the retry's error %q", err, retryErr)
			}
			fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.patch", "sessions.send")
			if got := acks.all(); len(got) != 1 || !got[0].FellBack {
				t.Fatalf("acks = %+v, want exactly the one fallback ack", got)
			}
		})
	}
}

func TestSendMessageNewerGenerationSkipsFallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	release := make(chan struct{})
	fg.on("sessions.send", gwStep{holdTurn: release, turnError: unknownGPT4})
	gs, acks, gen := armedSession(t, fg)

	turn := sendAsync(gs, "work")
	fg.waitFor(t, "sessions.send", 1)
	if ack := requestModel(gs, modelGPT55, gen+1); !ack.OK || ack.Status != types.SessionModelStatusPending {
		t.Fatalf("newer request ack = %+v, want ok pending", ack)
	}
	close(release)
	if res := awaitSend(t, turn); res.err == nil || res.err.Error() != unknownGPT4 {
		t.Fatalf("error = %v, want the original error", res.err)
	}
	fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.patch")
	assertPatch(t, fg.recorded()[2], "session-1", modelGPT55)
	if got := acks.all(); len(got) != 0 {
		t.Fatalf("acks = %+v, want none", got)
	}
	assertPersistedModel(t, bridgeModelState{Model: modelGPT55, Generation: gen + 1, AppliedModel: modelGPT55, AppliedGeneration: gen + 1})
}

func TestSendMessagePatchNullFailureReportsNotOK(t *testing.T) {
	for _, tc := range []struct {
		name      string
		step      gwStep
		transient bool
	}{
		{"gateway rejects", gwStep{errCode: "invalid_request", errMsg: "patch failed"}, false},
		{"transport", gwStep{closeConn: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			fg := newFakeGateway(t)
			fg.on("sessions.send", gwStep{turnError: unknownGPT4}, gwStep{reply: "never"})
			fg.on("sessions.patch", gwStep{}, tc.step)
			gs, acks, gen := armedSession(t, fg)
			_, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, nil)
			if err == nil || err.Error() != unknownGPT4 {
				t.Fatalf("error = %v, want the original error", err)
			}
			fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.patch")
			want := types.SessionModelAck{Source: types.SessionModelSourceTurn, Generation: gen, Transient: tc.transient,
				ErrorClass: types.SessionModelErrorUnknownModel, Model: modelGPT4o, Error: unknownGPT4}
			if got := acks.all(); len(got) != 1 || got[0] != want {
				t.Fatalf("acks = %+v, want [%+v]", got, want)
			}
			assertPersistedModel(t, bridgeModelState{Model: modelGPT4o, Generation: gen, AppliedModel: modelGPT4o, AppliedGeneration: gen})
		})
	}
}

// Session recovery owns the turn: a rotated or preserved session never also
// falls back, even when the error text classifies.
func TestSessionRecoveryErrorNeverTriggersTurnFallback(t *testing.T) {
	oldDelays := sessionLockConflictRetryDelays
	sessionLockConflictRetryDelays = []time.Duration{time.Millisecond}
	t.Cleanup(func() { sessionLockConflictRetryDelays = oldDelays })

	t.Run("rotated", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		fg := newFakeGateway(t)
		fg.on("sessions.send", gwStep{turnError: "The provider refused this request (category: reasoning_extraction). " + unknownGPT4})
		fg.on("sessions.create", gwStep{payload: map[string]string{"key": "session-2"}})
		gs, acks, gen := armedSession(t, fg)
		_, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, nil)
		var rotated *sessionRotatedError
		if !errors.As(err, &rotated) {
			t.Fatalf("error = %v, want a session rotation", err)
		}
		fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.abort", "sessions.create", "sessions.patch", "sessions.subscribe")
		// The fresh session re-applies the stage model; nothing falls back.
		assertPatch(t, fg.recorded()[4], "session-2", modelGPT4o)
		got := acks.all()
		if len(got) != 1 || got[0].Source != types.SessionModelSourceReapply || !got[0].OK {
			t.Fatalf("acks = %+v, want only the re-apply", got)
		}
		assertPersistedModel(t, bridgeModelState{Model: modelGPT4o, Generation: gen, AppliedModel: modelGPT4o, AppliedGeneration: gen})
	})

	t.Run("preserved", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		fg := newFakeGateway(t)
		fg.on("sessions.send", gwStep{turnError: "error: session file changed while embedded prompt lock was released; " + unknownGPT4})
		gs, acks, gen := armedSession(t, fg)
		_, err := gs.SendMessage(context.Background(), "work", "msg-1", nil, nil)
		var preserved *sessionPreservedError
		if !errors.As(err, &preserved) {
			t.Fatalf("error = %v, want a preserved session", err)
		}
		fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.abort")
		if got := acks.all(); len(got) != 0 {
			t.Fatalf("acks = %+v, want none", got)
		}
		assertPersistedModel(t, bridgeModelState{Model: modelGPT4o, Generation: gen, AppliedModel: modelGPT4o, AppliedGeneration: gen})
	})
}

// ─── T-B1.10, T-B1.11, T-B1.23, T-B1.25 runHubLoop ───────────────────────────

func TestRunHubLoopMessageWaitsForSessionModel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	release := make(chan struct{})
	fg.on("sessions.patch", gwStep{release: release})
	gs := fg.dial(t, "session-1")
	queue := &msgQueue{}
	hub := startHubLoop(t, gs, queue)
	gen := testGeneration()

	// The second switch waits behind the first without holding any session
	// lock, so only the barrier keeps the message behind it.
	hub.send(t, "session_model", hubModelPayload(modelGPT55, gen))
	hub.send(t, "session_model", hubModelPayload(modelGPT54, gen+1))
	hub.send(t, "message", map[string]string{"id": "turn-1", "content": "go"})
	fg.waitFor(t, "sessions.patch", 1)
	// The read loop accepted the message (barrier captured) while the first
	// switch is still blocked; the final order below proves it waited.
	deadline := time.After(5 * time.Second)
	for queue.activeTurns.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("hub loop did not accept the message")
		case <-time.After(time.Millisecond):
		}
	}
	fg.assertMethods(t, "sessions.patch")
	close(release)

	for _, want := range []int64{gen, gen + 1} {
		if ack := decodeAck(t, hub.next(t, "session_model_ack")); !ack.OK || ack.Source != types.SessionModelSourceRequest || ack.Generation != want {
			t.Fatalf("ack = %+v, want ok for generation %d", ack, want)
		}
	}
	reply := hub.next(t, "message")
	var payload map[string]string
	_ = json.Unmarshal(reply.Payload, &payload)
	if payload["content"] != "done" {
		t.Fatalf("reply = %s", reply.Payload)
	}
	fg.assertMethods(t, "sessions.patch", "sessions.patch", "sessions.send")
}

func TestRunHubLoopNotBlockedBySlowSwitches(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	first, second := make(chan struct{}), make(chan struct{})
	fg.on("sessions.patch", gwStep{release: first}, gwStep{release: second})
	gs := fg.dial(t, "session-1")
	hub := startHubLoop(t, gs, &msgQueue{})
	gen := testGeneration()

	hub.send(t, "session_model", hubModelPayload(modelGPT55, gen))
	hub.send(t, "session_model", hubModelPayload(modelGPT54, gen+1))
	fg.waitFor(t, "sessions.patch", 1)
	// The bridge read loop keeps serving the hub socket while both switches wait.
	pingCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := hub.conn.Ping(pingCtx); err != nil {
		t.Fatalf("hub keepalive while switches are pending: %v", err)
	}
	if got := len(fg.callsOf("sessions.patch")); got != 1 {
		t.Fatalf("patches before the first switch finished = %d, want 1 (switches are chained)", got)
	}
	close(first)
	fg.waitFor(t, "sessions.patch", 2)
	close(second)

	acks := []types.SessionModelAck{decodeAck(t, hub.next(t, "session_model_ack")), decodeAck(t, hub.next(t, "session_model_ack"))}
	if acks[0].Generation != gen || acks[1].Generation != gen+1 || !acks[0].OK || !acks[1].OK {
		t.Fatalf("acks = %+v, want both applied in arrival order", acks)
	}
	patches := fg.callsOf("sessions.patch")
	assertPatch(t, patches[0], "session-1", modelGPT55)
	assertPatch(t, patches[1], "session-1", modelGPT54)
	assertPersistedModel(t, bridgeModelState{Model: modelGPT54, Generation: gen + 1, AppliedModel: modelGPT54, AppliedGeneration: gen + 1})
}

// Queued inputs replayed on connect predate any switch read on the new
// connection, so they never wait on the switch chain.
func TestRunHubLoopReplayNotChainedBehindSwitches(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	fg.on("sessions.send", gwStep{reply: "replayed"})
	gs := fg.dial(t, "session-1")
	_, pending := gs.installSwitchBarrier() // a switch that never finishes
	defer close(pending)
	queue := &msgQueue{}
	queue.pushInput("turn-1", "go")
	hub := startHubLoop(t, gs, queue)

	reply := hub.next(t, "message")
	var payload map[string]string
	_ = json.Unmarshal(reply.Payload, &payload)
	if payload["content"] != "replayed" {
		t.Fatalf("reply = %s, want the replayed turn's reply", reply.Payload)
	}
	fg.assertMethods(t, "sessions.send")
}

func TestSendMessageFallbackSingleReplyFrame(t *testing.T) {
	assertSingleReply := func(t *testing.T, hub *hubPeer, want string) {
		t.Helper()
		reply := hub.next(t, "message")
		var payload map[string]string
		_ = json.Unmarshal(reply.Payload, &payload)
		if payload["content"] != want {
			t.Fatalf("reply = %s, want %q", reply.Payload, want)
		}
		// Nothing else reaches the hub as a reply for the turn.
		for deadline := time.After(300 * time.Millisecond); ; {
			select {
			case msg := <-hub.frames:
				if msg.Type == "message" || msg.Type == "session_model_ack" {
					t.Fatalf("extra frame after the reply: %s %s", msg.Type, msg.Payload)
				}
			case <-deadline:
				return
			}
		}
	}

	t.Run("live turn", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		fg := newFakeGateway(t)
		fg.on("sessions.send", gwStep{turnError: unknownGPT4}, gwStep{reply: "final answer"})
		gs := fg.dial(t, "session-1")
		hub := startHubLoop(t, gs, &msgQueue{})
		gen := testGeneration()
		hub.send(t, "session_model", hubModelPayload(modelGPT4o, gen))
		hub.send(t, "message", map[string]string{"id": "turn-1", "content": "go"})

		request := decodeAck(t, hub.next(t, "session_model_ack"))
		turn := decodeAck(t, hub.next(t, "session_model_ack"))
		if request.Source != types.SessionModelSourceRequest || !request.OK {
			t.Fatalf("first ack = %+v, want the request ack", request)
		}
		if turn.Source != types.SessionModelSourceTurn || !turn.FellBack || turn.Generation != gen || turn.ErrorClass != types.SessionModelErrorUnknownModel {
			t.Fatalf("second ack = %+v, want the turn fallback", turn)
		}
		assertSingleReply(t, hub, "final answer")
		fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.patch", "sessions.send")
	})

	t.Run("replayed turn", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		fg := newFakeGateway(t)
		fg.on("sessions.send", gwStep{turnError: unknownGPT4}, gwStep{reply: "final answer"})
		gs := fg.dial(t, "session-1")
		gen := testGeneration()
		mustApply(t, gs, modelGPT4o, gen)
		queue := &msgQueue{}
		queue.pushInput("turn-1", "go")
		hub := startHubLoop(t, gs, queue)

		turn := decodeAck(t, hub.next(t, "session_model_ack"))
		if turn.Source != types.SessionModelSourceTurn || !turn.FellBack || turn.Generation != gen {
			t.Fatalf("ack = %+v, want the turn fallback", turn)
		}
		assertSingleReply(t, hub, "final answer")
		fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.patch", "sessions.send")
	})
}

func TestModelAckQueuedWhenHubDown(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	queue := &msgQueue{}
	gen := testGeneration()
	reapply := types.SessionModelAck{Source: types.SessionModelSourceReapply, Generation: gen, OK: true, Status: types.SessionModelStatusReapplied}
	turn := types.SessionModelAck{Source: types.SessionModelSourceTurn, Generation: gen, OK: true, Status: types.SessionModelStatusFellBack,
		FellBack: true, ErrorClass: types.SessionModelErrorUnknownModel, Model: modelGPT4o}
	// Before the first hub connection, then with a dead hub socket.
	sessionModelAckWriter(queue, nil)(reapply)
	sessionModelAckWriter(queue, func(hubMsg) error { return errors.New("hub socket closed") })(turn)

	fg := newFakeGateway(t)
	gs := fg.dial(t, "session-1")
	hub := startHubLoop(t, gs, queue)
	if got := decodeAck(t, hub.next(t, "session_model_ack")); got != reapply {
		t.Fatalf("first replayed ack = %+v, want %+v", got, reapply)
	}
	if got := decodeAck(t, hub.next(t, "session_model_ack")); got != turn {
		t.Fatalf("second replayed ack = %+v, want %+v", got, turn)
	}
	if left := queue.drain(); len(left) != 0 {
		t.Fatalf("queue after replay = %+v, want empty", left)
	}
}
