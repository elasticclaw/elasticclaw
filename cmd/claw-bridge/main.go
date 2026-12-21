// claw-bridge runs on a provisioned VM and connects the local OpenClaw gateway
// to the ElasticClaw hub via WebSocket, proxying messages bidirectionally.
//
// Environment variables:
//
//	ELASTICCLAW_HUB_URL       - hub WebSocket URL (e.g. ws://hub.example.com)
//	ELASTICCLAW_CLAW_ID       - claw ID assigned by the hub
//	ELASTICCLAW_CLAW_TOKEN    - authentication token for the hub
//	ELASTICCLAW_GATEWAY       - local OpenClaw gateway address (default: localhost:18789)
//
// Bootstrap mode (--bootstrap or ELASTICCLAW_BOOTSTRAP=1):
//
//	ELASTICCLAW_BOOTSTRAP         - set to "1" to run bootstrap before normal bridge loop
//	ELASTICCLAW_NIX               - set to "true" to install Nix in background
//	ELASTICCLAW_DOCKER            - set to "true" to install Docker Engine
//	ELASTICCLAW_GATEWAY_PASSWORD  - OpenClaw gateway password
//	ELASTICCLAW_ONBOARD_FLAGS     - extra flags for openclaw onboard
//	OPENCLAW_DEFAULT_MODEL        - default agent model
//	(all LLM key env vars, LINEAR_API_KEY, etc. are passed through transparently)
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"

	"github.com/elasticclaw/elasticclaw/pkg/cliversion"
	"github.com/elasticclaw/elasticclaw/pkg/types"
	_ "modernc.org/sqlite"
)

var (
	Version             = "dev"
	Commit              = "none"
	BuildDate           = "unknown"
	gatewayProcessState struct {
		sync.RWMutex
		exited       bool
		restartCount int
		session      *gatewaySession
	}
	gatewayRestartBase int
	// These diagnostics fire once per dropped/event frame and must not flood the
	// diagnostics log when a gateway emits a busy foreign or task stream.
	foreignSessionDiagnosticCount atomic.Int64
	taskPayloadDiagnosticCount    atomic.Int64
)

// agentTurnTimeout bounds one agent turn. A turn spans an entire injected hub
// message, which for implementation tasks routinely includes installs and full
// test suites, so this is deliberately generous: exceeding it costs the whole
// session context, not just the current step.
//
// The bridge is the authority on the turn cap; the hub's busy-turn watchdog
// (defaultBusyTurnMax in pkg/hub/server.go) only recovers turns the bridge
// never closed. Raising this without raising that one makes the watchdog
// force-finish healthy long turns, so the two must move together.
const agentTurnTimeout = time.Hour

// ─── hub wire types ─────────────────────────────────────────────────────────

type hubMsg struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

func deliverInFlight(inf *inFlightState, result agentResult) {
	select {
	case inf.done <- result:
	default:
	}
}

func writeHubMessage(ctx context.Context, conn *websocket.Conn, msg hubMsg) error {
	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return wsjson.Write(writeCtx, conn, msg)
}

func startHubKeepalives(ctx context.Context, ping func(context.Context) error, onPingFailure func(), heartbeat func()) {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := ping(ctx); err != nil {
					log.Printf("[hub] ping failed: %v", err)
					onPingFailure()
					return
				}
			}
		}
	}()

	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				heartbeat()
			}
		}
	}()
}

// ─── Inbound message queue ───────────────────────────────────────────────────
// Queues entries when the hub connection is temporarily unavailable. Unprocessed
// user inputs older than msgQueueTTL are dropped to avoid starting a stale turn
// much later, but completed replies and error notices NEVER expire — losing a
// finished reply would silently discard work (commits, PRs) the agent already did.

const (
	msgQueueTTL = 10 * time.Minute
	msgQueueMax = 256 // total entries; oldest inputs are evicted on overflow
)

type queuedKind int

const (
	queuedInput   queuedKind = iota // user message not yet processed
	queuedReply                     // completed agent reply awaiting delivery
	queuedNotice                    // error notice to surface to the hub
	queuedControl                   // recovery edge awaiting delivery to the hub
)

type queuedMsg struct {
	kind      queuedKind
	content   string
	messageID string
	control   hubMsg
	queuedAt  time.Time
}

type msgQueue struct {
	activeTurns atomic.Int64 // accepted inputs, including queued and replayed turns
	mu          sync.Mutex
	msgs        []queuedMsg

	// dropped tracks inputs discarded (TTL or overflow) while the hub was
	// unreachable, so drain() can tell the hub instead of losing them silently.
	dropped         int
	droppedPreviews []string
}

type messageDeduper struct {
	mu    sync.Mutex
	ids   map[string]struct{}
	order []string
}

func newMessageDeduper() *messageDeduper { return &messageDeduper{ids: make(map[string]struct{})} }

// seen records id and reports whether it has already been processed.
func (d *messageDeduper) seen(id string) bool {
	if id == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.ids[id]; ok {
		return true
	}
	d.ids[id] = struct{}{}
	d.order = append(d.order, id)
	if len(d.order) > 128 {
		delete(d.ids, d.order[0])
		d.order = d.order[1:]
	}
	return false
}

// recordDropLocked notes a dropped input for the reconnect notice. Caller holds mu.
func (q *msgQueue) recordDropLocked(content string) {
	q.dropped++
	if len(q.droppedPreviews) < 10 {
		q.droppedPreviews = append(q.droppedPreviews, content[:min(len(content), 60)])
	}
}

// enqueueLocked appends an entry, enforcing msgQueueMax by evicting the oldest
// input. Replies/notices are never evicted; if no input can be evicted the queue
// is allowed to grow so completed replies are never lost. Caller holds mu.
func (q *msgQueue) enqueueLocked(m queuedMsg) {
	if len(q.msgs) >= msgQueueMax {
		for i, existing := range q.msgs {
			if existing.kind == queuedInput {
				q.recordDropLocked(existing.content)
				q.activeTurns.Add(-1)
				q.msgs = append(q.msgs[:i], q.msgs[i+1:]...)
				break
			}
		}
	}
	q.msgs = append(q.msgs, m)
}

// pushInput queues an unprocessed user message (subject to TTL).
func (q *msgQueue) pushInput(messageID, content string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.activeTurns.Add(1)
	q.enqueueLocked(queuedMsg{kind: queuedInput, messageID: messageID, content: content, queuedAt: time.Now()})
}

// pushReply queues a completed agent reply awaiting delivery (never expires).
func (q *msgQueue) pushReply(content string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.enqueueLocked(queuedMsg{kind: queuedReply, content: content, queuedAt: time.Now()})
}

// pushControl queues a recovery edge that could not be written. It must be
// replayed before its empty reply: the hub only continues a preserved session
// after seeing this edge, while the reply alone is intentionally discarded.
func (q *msgQueue) pushControl(msg hubMsg) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.enqueueLocked(queuedMsg{kind: queuedControl, control: msg, queuedAt: time.Now()})
}

// requeue re-inserts an entry preserving its original queuedAt (used when a
// queued reply/notice fails to deliver again).
func (q *msgQueue) requeue(m queuedMsg) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.enqueueLocked(m)
}

// drain returns all deliverable entries and clears the queue. Expired inputs are
// discarded but counted; if any were dropped a synthesized notice is prepended so
// the hub learns about the loss on reconnect instead of it vanishing silently.
func (q *msgQueue) drain() []queuedMsg {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []queuedMsg
	for _, m := range q.msgs {
		if m.kind == queuedInput && time.Since(m.queuedAt) >= msgQueueTTL {
			log.Printf("[bridge] dropped queued input (TTL exceeded): %q", m.content[:min(len(m.content), 60)])
			q.recordDropLocked(m.content)
			q.activeTurns.Add(-1)
			continue
		}
		out = append(out, m)
	}
	q.msgs = nil

	if q.dropped > 0 {
		notice := queuedMsg{
			kind:     queuedNotice,
			content:  fmt.Sprintf("⚠️ claw-bridge: %d queued message(s) were dropped while the hub was unreachable: %s", q.dropped, strings.Join(q.droppedPreviews, " | ")),
			queuedAt: time.Now(),
		}
		out = append([]queuedMsg{notice}, out...)
		q.dropped = 0
		q.droppedPreviews = nil
	}
	return out
}

// replayQueued delivers queued entries after reconnect. Completed replies,
// notices, and recovery edges are written directly to the hub; only unprocessed
// inputs re-run a turn.
func replayQueued(queue *msgQueue, deliver func(role, content string) error, deliverControl func(hubMsg) error, runTurn func(messageID, content string)) {
	for _, m := range queue.drain() {
		switch m.kind {
		case queuedReply, queuedNotice:
			if err := deliver("claw", m.content); err != nil {
				log.Printf("[bridge] replay deliver failed, re-queuing: %v", err)
				queue.requeue(m)
			}
		case queuedControl:
			if err := deliverControl(m.control); err != nil {
				log.Printf("[bridge] replay recovery edge failed, re-queuing: %v", err)
				queue.requeue(m)
			}
		default: // queuedInput
			runTurn(m.messageID, m.content)
			queue.activeTurns.Add(-1)
		}
	}
}

// ─── openclaw gateway wire types ────────────────────────────────────────────

type gwFrame struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Event   string          `json:"event,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	OK      bool            `json:"ok,omitempty"`
	Error   *gwError        `json:"error,omitempty"`
	Seq     int             `json:"seq,omitempty"`
}

type gwError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ─── openclaw config structs ─────────────────────────────────────────────────

type openclawConfig struct {
	Gateway struct {
		Auth struct {
			Mode     string `json:"mode"`
			Token    string `json:"token"`
			Password string `json:"password"`
		} `json:"auth"`
		Remote struct {
			Token    string `json:"token"`
			Password string `json:"password"`
		} `json:"remote"`
		Port int `json:"port"`
	} `json:"gateway"`
}

type deviceIdentity struct {
	DeviceID      string `json:"deviceId"`
	PublicKeyPem  string `json:"publicKeyPem"`
	PrivateKeyPem string `json:"privateKeyPem"`
}

// ─── session key persistence ──────────────────────────────────────────────────

type bridgeSessionFile struct {
	SessionKey string `json:"sessionKey"`
	bridgeModelState
}

// bridgeModelState is the persisted session model intent. Generation 0 means
// the bridge never received a session_model, so nothing is re-applied.
type bridgeModelState struct {
	Model              string `json:"model,omitempty"`
	Generation         int64  `json:"generation,omitempty"`
	AppliedModel       string `json:"applied_model,omitempty"`
	AppliedGeneration  int64  `json:"applied_generation,omitempty"`
	FellBackGeneration int64  `json:"fell_back_generation,omitempty"`
	FellBackClass      string `json:"fell_back_class,omitempty"`
}

// maxModelGenerationSkew bounds a persisted generation: hub generations are
// wall-clock nanoseconds, so anything further ahead is treated as corrupt.
const maxModelGenerationSkew = 24 * time.Hour

// sessionFileMu serializes every reader and writer of bridge-session.json so
// a session-key save and a model save never lose each other's fields.
var sessionFileMu sync.Mutex

type cliAuthBundle struct {
	Files map[string]string `json:"files"`
}

func bridgeSessionPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".elasticclaw")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return filepath.Join(dir, "bridge-session.json"), nil
}

func loadBridgeSession() string {
	sessionFileMu.Lock()
	defer sessionFileMu.Unlock()
	return readBridgeSessionFileLocked().SessionKey
}

// loadBridgeModel returns the persisted model intent, clearing it when a
// generation lies implausibly far in the future.
func loadBridgeModel() bridgeModelState {
	sessionFileMu.Lock()
	defer sessionFileMu.Unlock()
	state := readBridgeSessionFileLocked().bridgeModelState
	limit := time.Now().Add(maxModelGenerationSkew).UnixNano()
	if state.Generation > limit || state.AppliedGeneration > limit || state.FellBackGeneration > limit {
		log.Printf("[session] persisted model generation is in the future; clearing model intent")
		return bridgeModelState{}
	}
	return state
}

// readBridgeSessionFileLocked returns zero values for a missing or invalid
// file. Caller holds sessionFileMu.
func readBridgeSessionFileLocked() bridgeSessionFile {
	path, err := bridgeSessionPath()
	if err != nil {
		return bridgeSessionFile{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return bridgeSessionFile{}
	}
	var f bridgeSessionFile
	if err := json.Unmarshal(data, &f); err != nil {
		return bridgeSessionFile{}
	}
	return f
}

// updateBridgeSessionFile read-modify-writes bridge-session.json under
// sessionFileMu.
func updateBridgeSessionFile(update func(*bridgeSessionFile)) {
	sessionFileMu.Lock()
	defer sessionFileMu.Unlock()
	path, err := bridgeSessionPath()
	if err != nil {
		log.Printf("[session] failed to resolve session path: %v", err)
		return
	}
	f := readBridgeSessionFileLocked()
	update(&f)
	data, _ := json.Marshal(f)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		log.Printf("[session] failed to save session: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("[session] failed to save session: %v", err)
	}
}

func saveBridgeSession(key string) {
	updateBridgeSessionFile(func(f *bridgeSessionFile) { f.SessionKey = key })
}

// saveBridgeModel persists the model intent, preserving the session key.
func saveBridgeModel(state bridgeModelState) {
	updateBridgeSessionFile(func(f *bridgeSessionFile) { f.bridgeModelState = state })
}

// ─── openclaw gateway client ─────────────────────────────────────────────────

type gatewayClient struct {
	addr     string
	token    string // gateway auth token (may be empty for password auth)
	password string // gateway auth password (may be empty for token auth)
	device   *deviceIdentity
	home     string

	// onModelAck reports bridge-initiated session_model_ack frames (reapply
	// and turn). Copied into each gatewaySession; runHubLoop swaps in the live
	// hub writer.
	onModelAck func(types.SessionModelAck)
}

func loadGatewayClient(ctx context.Context, addr string) (*gatewayClient, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("user home: %w", err)
	}

	cfgPath := filepath.Join(home, ".openclaw", "openclaw.json")
	cfgData, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("read openclaw.json: %w", err)
	}
	var cfg openclawConfig
	if err := json.Unmarshal(cfgData, &cfg); err != nil {
		return nil, fmt.Errorf("parse openclaw.json: %w", err)
	}

	dev, err := loadOrCreateDeviceIdentity(ctx)
	if err != nil {
		return nil, fmt.Errorf("device identity: %w", err)
	}
	log.Printf("[gateway] device identity %s", dev.DeviceID)

	// Determine auth based on the gateway's configured mode.
	// ELASTICCLAW_GATEWAY_PASSWORD is only used when mode is password (or unset).
	var token, password string
	switch cfg.Gateway.Auth.Mode {
	case "token":
		// Token mode: use the token from config, with remote token as fallback.
		token = cfg.Gateway.Auth.Token
		if token == "" {
			token = cfg.Gateway.Remote.Token
		}
	default:
		// Password mode (or legacy): config takes priority; env vars are fallback only.
		// The gateway generates its own auth password and writes it to gateway.auth.password.
		// Env var overrides would send the bootstrap password instead of the gateway's
		// current password, causing a mismatch.
		token = cfg.Gateway.Auth.Token
		password = cfg.Gateway.Auth.Password
		if token == "" {
			token = cfg.Gateway.Remote.Token
		}
		if password == "" {
			password = cfg.Gateway.Remote.Password
		}
		if password == "" {
			if envPw := os.Getenv("OPENCLAW_GATEWAY_PASSWORD"); envPw != "" {
				password = envPw
			}
			if envPw := os.Getenv("ELASTICCLAW_GATEWAY_PASSWORD"); envPw != "" {
				password = envPw
			}
		}
		if password != "" {
			token = ""
		}
	}

	return &gatewayClient{
		addr:     addr,
		token:    token,
		password: password,
		device:   dev,
		home:     home,
	}, nil
}

// randomID generates a UUID-like random ID.
func randomID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// base64URLEncode returns standard base64url (no padding).
func base64URLEncode(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// ed25519Sign signs payload with the PEM-encoded private key.
func ed25519Sign(privateKeyPem string, payload []byte) (string, error) {
	block, _ := pem.Decode([]byte(privateKeyPem))
	if block == nil {
		return "", fmt.Errorf("failed to decode PEM block")
	}
	// PKCS#8 Ed25519 private key: last 32 bytes are the seed
	if len(block.Bytes) < 32 {
		return "", fmt.Errorf("PEM key too short: %d bytes", len(block.Bytes))
	}
	seed := block.Bytes[len(block.Bytes)-32:]
	privKey := ed25519.NewKeyFromSeed(seed)
	sig := ed25519.Sign(privKey, payload)
	return base64URLEncode(sig), nil
}

// ed25519PublicKeyRaw extracts raw 32-byte public key from PEM.
func ed25519PublicKeyRaw(publicKeyPem string) (string, error) {
	block, _ := pem.Decode([]byte(publicKeyPem))
	if block == nil {
		return "", fmt.Errorf("failed to decode public key PEM")
	}
	// SPKI Ed25519: last 32 bytes are the raw key
	if len(block.Bytes) < 32 {
		return "", fmt.Errorf("public key PEM too short")
	}
	raw := block.Bytes[len(block.Bytes)-32:]
	return base64URLEncode(raw), nil
}

// buildDevicePayloadV3 matches OpenClaw's buildDeviceAuthPayloadV3.
// token is the gateway auth token (empty string for password auth).
func buildDevicePayloadV3(deviceID, clientID, clientMode, role string, scopes []string, signedAtMs int64, token, nonce, platform string) string {
	return strings.Join([]string{
		"v3",
		deviceID,
		clientID,
		clientMode,
		role,
		strings.Join(scopes, ","),
		fmt.Sprintf("%d", signedAtMs),
		token,
		nonce,
		platform,
		"", // deviceFamily
	}, "|")
}

const (
	clientID   = "cli"
	clientMode = "cli"
	gwRole     = "operator"
)

const gatewayReconnectTimeout = 30 * time.Second

var defaultScopes = []string{
	"operator.admin",
	"operator.read",
	"operator.write",
	"operator.approvals",
	"operator.pairing",
}

// connectToGateway opens a WebSocket to the gateway, performs the auth
// handshake, and returns the live connection.
func (gc *gatewayClient) connectToGateway(ctx context.Context) (*websocket.Conn, error) {
	gwURL := fmt.Sprintf("ws://%s", gc.addr)
	conn, _, err := websocket.Dial(ctx, gwURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"User-Agent": {"claw-bridge/1.0"}},
	})
	if err != nil {
		return nil, fmt.Errorf("dial gateway: %w", err)
	}
	conn.SetReadLimit(32 * 1024 * 1024) // 32MB — gateway responses can be large

	// Expect connect.challenge event
	var challenge gwFrame
	if err := wsjson.Read(ctx, conn, &challenge); err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("read challenge: %w", err)
	}
	if challenge.Event != "connect.challenge" {
		conn.CloseNow()
		return nil, fmt.Errorf("expected connect.challenge, got event=%q", challenge.Event)
	}

	var chalPayload struct {
		Nonce string `json:"nonce"`
		TS    int64  `json:"ts"`
	}
	if err := json.Unmarshal(challenge.Payload, &chalPayload); err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("parse challenge payload: %w", err)
	}
	nonce := chalPayload.Nonce
	// The gateway rejects device proofs whose signedAt drifts more than 2
	// minutes; anchor to the challenge timestamp like the upstream client.
	signedAtMs := chalPayload.TS
	if signedAtMs <= 0 {
		signedAtMs = time.Now().UnixMilli()
	}
	instanceID := randomID()

	// Build device signature
	// signatureToken = authToken when using token auth; empty when using password auth
	signatureToken := gc.token // empty string for password auth
	payloadStr := buildDevicePayloadV3(
		gc.device.DeviceID, clientID, clientMode, gwRole, defaultScopes,
		signedAtMs, signatureToken, nonce, "linux",
	)
	sig, err := ed25519Sign(gc.device.PrivateKeyPem, []byte(payloadStr))
	if err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("sign device payload: %w", err)
	}
	pubKey, err := ed25519PublicKeyRaw(gc.device.PublicKeyPem)
	if err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("extract public key: %w", err)
	}

	// Build auth object
	var auth map[string]interface{}
	if gc.password != "" {
		auth = map[string]interface{}{"password": gc.password}
	} else {
		auth = map[string]interface{}{"token": gc.token}
	}

	connectParams := map[string]interface{}{
		"minProtocol": 4,
		"maxProtocol": 4,
		"client": map[string]interface{}{
			"id":         clientID,
			"version":    Version,
			"platform":   "linux",
			"mode":       clientMode,
			"instanceId": instanceID,
		},
		"caps":   []string{},
		"auth":   auth,
		"role":   gwRole,
		"scopes": defaultScopes,
		"device": map[string]interface{}{
			"id":        gc.device.DeviceID,
			"publicKey": pubKey,
			"signature": sig,
			"signedAt":  signedAtMs,
			"nonce":     nonce,
		},
	}
	connectParamsJSON, _ := json.Marshal(connectParams)

	reqID := randomID()
	connectReq := gwFrame{
		Type:   "req",
		ID:     reqID,
		Method: "connect",
		Params: connectParamsJSON,
	}
	if err := wsjson.Write(ctx, conn, connectReq); err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("send connect: %w", err)
	}

	// Read responses until we get our connect reply
	for {
		var resp gwFrame
		if err := wsjson.Read(ctx, conn, &resp); err != nil {
			conn.CloseNow()
			return nil, fmt.Errorf("read connect response: %w", err)
		}
		if resp.Type == "res" && resp.ID == reqID {
			if !resp.OK {
				msg := "unknown error"
				if resp.Error != nil {
					msg = resp.Error.Message
				}
				conn.CloseNow()
				return nil, fmt.Errorf("connect rejected: %s", msg)
			}
			log.Printf("[gateway] connected (protocol 4)")
			return conn, nil
		}
		// Skip health/tick events during handshake
	}
}

// ─── persistent gateway session ──────────────────────────────────────────────

type agentResult struct {
	text string
	err  error
	// undeliverable is set when OpenClaw ended the turn without a deliverable
	// answer; see undeliverableTurnReason.
	undeliverable string
}

// undeliverableTurnReason reports why a lifecycle end closed a turn without a
// deliverable answer. OpenClaw 2026.9.4 keeps its terminalError
// (non_deliverable_terminal_turn) in the trajectory file only; on the gateway
// wire the run's lifecycle end carries livenessState, which its own terminal
// classification (resolveAgentRunTerminalFacts) treats as a failure when
// "abandoned" (incomplete turn, e.g. reasoning-only retries exhausted) or
// "blocked". Aborts keep their existing handling.
func undeliverableTurnReason(livenessState, stopReason string, aborted bool) string {
	state := strings.ToLower(strings.TrimSpace(livenessState))
	if aborted || (state != "abandoned" && state != "blocked") {
		return ""
	}
	reason := "agent turn ended without a deliverable answer: livenessState=" + state
	if stopReason = strings.TrimSpace(stopReason); stopReason != "" {
		reason += " stopReason=" + stopReason
	}
	return reason
}

type deliverableTurnKey struct{}

// requireDeliverableTurn makes SendMessage fail a turn OpenClaw ended without
// a deliverable answer instead of returning it as a completed reply. Workflow
// v2 agent tasks opt in so the hub applies their failure transitions.
func requireDeliverableTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, deliverableTurnKey{}, true)
}

func deliverableTurnRequired(ctx context.Context) bool {
	required, _ := ctx.Value(deliverableTurnKey{}).(bool)
	return required
}

type agentActivity struct {
	Kind           string `json:"kind"`
	Stream         string `json:"stream,omitempty"`
	Phase          string `json:"phase,omitempty"`
	Tool           string `json:"tool,omitempty"`
	Detail         string `json:"detail,omitempty"`
	Command        string `json:"command,omitempty"`
	Path           string `json:"path,omitempty"`
	URL            string `json:"url,omitempty"`
	Message        string `json:"message,omitempty"`
	Error          string `json:"error,omitempty"`
	CallID         string `json:"call_id,omitempty"`
	DurationMs     int64  `json:"duration_ms,omitempty"`
	ExitCode       *int   `json:"exit_code,omitempty"`
	Result         string `json:"result,omitempty"`
	SubagentName   string `json:"subagent_name,omitempty"`
	SubagentType   string `json:"subagent_type,omitempty"`
	SubagentModel  string `json:"subagent_model,omitempty"`
	SubagentPrompt string `json:"subagent_prompt,omitempty"`
}

// inFlightToolCall is an unresolved tool start awaiting its terminal event.
// The content signature is kept so terminals that omit the payload call ID can
// still find their start, whether the start's ID was payload-provided or
// synthesized.
type inFlightToolCall struct {
	startedAt time.Time
	base      string
}

// inFlightState tracks a single in-progress agent turn.
type inFlightState struct {
	// conn is the gateway connection the turn's sessions.send goes out on. A
	// disconnect only fails the turn when it happened on this connection.
	conn                *websocket.Conn
	onChunk             func(string)
	onActivity          func(agentActivity)
	slashCommand        bool
	fullText            strings.Builder
	textMu              sync.Mutex
	transcriptOnce      sync.Once
	done                chan agentResult
	mu                  sync.Mutex
	activeTool          *agentActivity
	activeToolStartedAt time.Time
	lastToolPulseAt     time.Time
	modelWaitStartedAt  time.Time
	lastModelPulseAt    time.Time
	inFlightCalls       map[string]inFlightToolCall
	callOccurrences     map[string]int
	// lifecycleErrorPending is set (under mu) when a lifecycle error arrived
	// and deliverLifecycleError owns this turn's terminal result.
	lifecycleErrorPending bool
}

// appendLifecycleErrorCause preserves OpenClaw's existing user-facing error
// while adding the provider cause recovered from the transcript. OpenClaw
// 2026.9.4 deliberately sanitizes lifecycle error events, so the raw transcript
// assistant message's errorMessage (read through sessions.get, see
// deliverLifecycleError) is the only wire-visible copy of failures such as the
// NEXT-1294 malformed tool-call JSON response.
func appendLifecycleErrorCause(message, cause string) string {
	message = strings.TrimSpace(message)
	cause = strings.TrimSpace(cause)
	if cause == "" || strings.Contains(strings.ToLower(message), strings.ToLower(cause)) {
		return message
	}
	if message == "" {
		return cause
	}
	return message + ": " + cause
}

func lastAssistantErrorMessage(payload json.RawMessage) string {
	var history struct {
		Messages []struct {
			Role         string `json:"role"`
			StopReason   string `json:"stopReason"`
			ErrorMessage string `json:"errorMessage"`
		} `json:"messages"`
	}
	if json.Unmarshal(payload, &history) != nil {
		return ""
	}
	// Only the current turn counts: a user message before any assistant reply
	// means the failed turn's assistant message is not in the transcript, and
	// an older turn's errorMessage must never be attached to this failure.
	for i := len(history.Messages) - 1; i >= 0; i-- {
		message := history.Messages[i]
		if message.Role == "user" {
			return ""
		}
		if message.Role != "assistant" {
			continue
		}
		if message.StopReason == "error" {
			return strings.TrimSpace(message.ErrorMessage)
		}
		return ""
	}
	return ""
}

func chatMessageText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return strings.TrimSpace(text)
	}
	var blocks []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Content string `json:"content"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		if block.Type != "" && block.Type != "text" && block.Type != "message" {
			continue
		}
		if value := strings.TrimSpace(firstNonEmpty(block.Text, block.Content)); value != "" {
			parts = append(parts, value)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

const (
	sessionDigestAssistantMax   = 5
	sessionDigestAssistantRunes = 600
	sessionDigestToolCallMax    = 20
	sessionDigestToolArgRunes   = 200
	sessionDigestTotalBytes     = 8192
)

// sessionTranscriptLog keeps bounded, already-sanitized context for recovery.
type sessionTranscriptLog struct {
	mu        sync.Mutex
	key       string
	assistant []string
	tools     []types.SessionDigestToolCall
	seen      map[string]bool
	toolKeys  []string
	truncated bool
}

func (l *sessionTranscriptLog) reset(key string) {
	l.mu.Lock()
	l.key = key
	l.assistant = nil
	l.tools = nil
	l.seen = nil
	l.toolKeys = nil
	l.truncated = false
	l.mu.Unlock()
}

func (l *sessionTranscriptLog) noteAssistant(text string) {
	text = sanitizeSessionDigestText(text)
	if text == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if utf8.RuneCountInString(text) > sessionDigestAssistantRunes {
		text = string([]rune(text)[:sessionDigestAssistantRunes])
		l.truncated = true
	}
	l.assistant = append(l.assistant, text)
	if len(l.assistant) > sessionDigestAssistantMax {
		l.assistant = l.assistant[1:]
		l.truncated = true
	}
}

func (l *sessionTranscriptLog) noteTool(a agentActivity) {
	if a.Kind != "tool" {
		return
	}
	phase := strings.ToLower(strings.TrimSpace(a.Phase))
	if phase != "running" && phase != "start" && phase != "started" && phase != "in_progress" && !isToolTerminalPhase(phase) {
		return
	}
	args := sanitizeSessionDigestText(firstNonEmpty(a.Command, a.Path, a.URL, a.Detail))
	tool := sanitizeSessionDigestText(a.Tool)
	key := a.CallID
	if key == "" {
		key = tool + "\x00" + args
	}
	keyHash := sha256.Sum256([]byte(key))
	key = fmt.Sprintf("%x", keyHash)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string]bool{}
	}
	if l.seen[key] {
		return
	}
	l.seen[key] = true
	l.toolKeys = append(l.toolKeys, key)
	if utf8.RuneCountInString(args) > sessionDigestToolArgRunes {
		args = string([]rune(args)[:sessionDigestToolArgRunes])
		l.truncated = true
	}
	if utf8.RuneCountInString(tool) > sessionDigestToolArgRunes {
		tool = string([]rune(tool)[:sessionDigestToolArgRunes])
		l.truncated = true
	}
	l.tools = append(l.tools, types.SessionDigestToolCall{Tool: tool, Args: args})
	if len(l.tools) > sessionDigestToolCallMax {
		l.tools = l.tools[1:]
		delete(l.seen, l.toolKeys[0])
		l.toolKeys = l.toolKeys[1:]
		l.truncated = true
	}
}

func (l *sessionTranscriptLog) snapshot() *types.SessionDigest {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.assistant) == 0 && len(l.tools) == 0 {
		return nil
	}
	d := &types.SessionDigest{AssistantMessages: append([]string(nil), l.assistant...), ToolCalls: append([]types.SessionDigestToolCall(nil), l.tools...), Truncated: l.truncated}
	for {
		b, _ := json.Marshal(d)
		if len(b) <= sessionDigestTotalBytes {
			return d
		}
		if len(d.ToolCalls) > 0 {
			d.ToolCalls = d.ToolCalls[1:]
			d.Truncated = true
			continue
		}
		if len(d.AssistantMessages) > 0 {
			d.AssistantMessages = d.AssistantMessages[1:]
			d.Truncated = true
			continue
		}
		return nil
	}
}

var sessionIndexPath = func() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".openclaw", "agents", "main", "sessions", "sessions.json")
}

// resolveSessionTranscriptPath is best-effort: unknown index shapes or missing
// files simply omit the optional transcript path from recovery edges.
func resolveSessionTranscriptPath(sessionKey string) string {
	data, err := os.ReadFile(sessionIndexPath())
	if err != nil {
		return ""
	}
	var index map[string]struct {
		SessionFile string `json:"sessionFile"`
		SessionID   string `json:"sessionId"`
	}
	if json.Unmarshal(data, &index) != nil {
		return ""
	}
	entry, ok := index[sessionKey]
	if !ok {
		return ""
	}
	path := entry.SessionFile
	if path == "" && entry.SessionID != "" {
		path = entry.SessionID + ".jsonl"
	}
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(filepath.Dir(sessionIndexPath()), path)
	}
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return ""
	}
	return path
}

func (inf *inFlightState) assistantText() string {
	inf.textMu.Lock()
	defer inf.textMu.Unlock()
	return inf.fullText.String()
}

func (inf *inFlightState) emitActivity(a agentActivity) {
	if inf.onActivity != nil {
		inf.onActivity(a)
	}
}

func (inf *inFlightState) noteActivity(a agentActivity) {
	if a.Kind != "tool" {
		return
	}
	phase := strings.ToLower(strings.TrimSpace(a.Phase))
	inf.mu.Lock()
	defer inf.mu.Unlock()
	switch phase {
	case "running", "start", "started", "in_progress":
		copy := a
		if inf.activeTool == nil || inf.activeTool.Tool != copy.Tool || inf.activeTool.Command != copy.Command || inf.activeTool.Path != copy.Path || inf.activeTool.URL != copy.URL {
			inf.activeToolStartedAt = time.Now()
			inf.lastToolPulseAt = time.Time{}
		}
		inf.activeTool = &copy
		inf.modelWaitStartedAt = time.Time{}
		inf.lastModelPulseAt = time.Time{}
	case "completed", "complete", "done", "failed", "error", "cancelled", "canceled":
		inf.activeTool = nil
		inf.activeToolStartedAt = time.Time{}
		inf.lastToolPulseAt = time.Time{}
		inf.modelWaitStartedAt = time.Now()
		inf.lastModelPulseAt = time.Time{}
	}
}

func isToolStartPhase(phase string) bool {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "running", "start", "started", "in_progress":
		return true
	}
	return false
}

func isToolTerminalPhase(phase string) bool {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "completed", "complete", "done", "failed", "error", "cancelled", "canceled":
		return true
	}
	return false
}

func toolCallSignature(stream, tool, command, path, url string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{stream, tool, command, path, url}, "\x00")))
	return fmt.Sprintf("%x", sum[:])[:12]
}

// resolveToolCall records starts and matches terminal events to their start.
// Gateway payload IDs win; synthesized IDs distinguish repeated identical calls.
func (inf *inFlightState) resolveToolCall(a *agentActivity, now time.Time) {
	if a.Kind != "tool" {
		return
	}
	inf.mu.Lock()
	defer inf.mu.Unlock()
	if inf.inFlightCalls == nil {
		inf.inFlightCalls = make(map[string]inFlightToolCall)
	}
	if inf.callOccurrences == nil {
		inf.callOccurrences = make(map[string]int)
	}
	base := toolCallSignature(a.Stream, a.Tool, a.Command, a.Path, a.URL)
	if a.CallID == "" {
		// Match by content signature: earliest unresolved start with the same
		// signature, regardless of whether its ID was payload-provided or
		// synthesized. Terminals adopt (and close) it; repeated start/progress
		// events without an ID reuse it instead of piling up one phantom
		// in-flight call per progress update.
		var matchedID string
		var matchedAt time.Time
		for id, call := range inf.inFlightCalls {
			if call.base == base && (matchedAt.IsZero() || call.startedAt.Before(matchedAt)) {
				matchedID, matchedAt = id, call.startedAt
			}
		}
		if matchedID != "" {
			a.CallID = matchedID
			if isToolTerminalPhase(a.Phase) {
				a.DurationMs = now.Sub(matchedAt).Milliseconds()
				delete(inf.inFlightCalls, matchedID)
			}
			return
		}
		inf.callOccurrences[base]++
		a.CallID = fmt.Sprintf("%s-%d", base, inf.callOccurrences[base])
	}
	if isToolStartPhase(a.Phase) {
		if _, exists := inf.inFlightCalls[a.CallID]; !exists {
			inf.inFlightCalls[a.CallID] = inFlightToolCall{startedAt: now, base: base}
		}
	} else if isToolTerminalPhase(a.Phase) {
		if call, exists := inf.inFlightCalls[a.CallID]; exists {
			a.DurationMs = now.Sub(call.startedAt).Milliseconds()
			delete(inf.inFlightCalls, a.CallID)
		}
	}
}

func (inf *inFlightState) noteAssistantChunk() {
	inf.mu.Lock()
	defer inf.mu.Unlock()
	inf.modelWaitStartedAt = time.Time{}
	inf.lastModelPulseAt = time.Time{}
}

func (inf *inFlightState) toolProgressPulse() (agentActivity, bool) {
	inf.mu.Lock()
	defer inf.mu.Unlock()
	if inf.activeTool == nil || inf.activeToolStartedAt.IsZero() {
		return agentActivity{}, false
	}
	now := time.Now()
	elapsed := now.Sub(inf.activeToolStartedAt)
	if elapsed < 90*time.Second {
		return agentActivity{}, false
	}
	if !inf.lastToolPulseAt.IsZero() && now.Sub(inf.lastToolPulseAt) < 60*time.Second {
		return agentActivity{}, false
	}
	inf.lastToolPulseAt = now
	pulse := *inf.activeTool
	pulse.Phase = "running"
	pulse.Message = fmt.Sprintf("running for %s", formatActivityDuration(elapsed))
	return pulse, true
}

func (inf *inFlightState) modelProgressPulse() (agentActivity, bool) {
	inf.mu.Lock()
	defer inf.mu.Unlock()
	if inf.activeTool != nil || inf.modelWaitStartedAt.IsZero() {
		return agentActivity{}, false
	}
	now := time.Now()
	elapsed := now.Sub(inf.modelWaitStartedAt)
	if elapsed < 90*time.Second {
		return agentActivity{}, false
	}
	if !inf.lastModelPulseAt.IsZero() && now.Sub(inf.lastModelPulseAt) < 60*time.Second {
		return agentActivity{}, false
	}
	inf.lastModelPulseAt = now
	return agentActivity{
		Kind:    "model_started",
		Message: fmt.Sprintf("waiting for %s", formatActivityDuration(elapsed)),
	}, true
}

func cleanAgentActivity(a agentActivity) agentActivity {
	a.Tool = sanitizeActivityText(a.Tool)
	a.Detail = sanitizeActivityText(a.Detail)
	a.Command = sanitizeActivityText(a.Command)
	a.Path = sanitizeActivityText(a.Path)
	a.URL = sanitizeActivityText(a.URL)
	a.Message = sanitizeActivityText(a.Message)
	a.Error = sanitizeActivityText(a.Error)
	a.CallID = sanitizeActivityText(a.CallID)
	a.SubagentName = sanitizeActivityText(a.SubagentName)
	a.SubagentType = sanitizeActivityText(a.SubagentType)
	a.SubagentModel = sanitizeActivityText(a.SubagentModel)
	a.SubagentPrompt = sanitizeActivityTextLimit(truncateResult(a.SubagentPrompt, 500), 0)
	// Truncate before redacting: results can be megabytes of tool output, and
	// the redaction scan lowercases the remaining string once per replacer. A
	// secret split by the cut still redacts — the prefix match runs to
	// end-of-string. Redaction may grow the text slightly; that is fine.
	a.Result = sanitizeActivityTextLimit(truncateResult(a.Result, 2000), 0)
	return a
}

func sanitizeActivityText(value string) string {
	return sanitizeActivityTextLimit(value, 2000)
}

func sanitizeActivityTextLimit(value string, max int) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	replacers := []struct {
		prefix string
		value  string
	}{
		{"Bearer ", "Bearer [redacted]"},
		{"token=", "token=[redacted]"},
		{"access_token=", "access_token=[redacted]"},
		{"api_key=", "api_key=[redacted]"},
		{"OPENAI_API_KEY=", "OPENAI_API_KEY=[redacted]"},
		{"ANTHROPIC_API_KEY=", "ANTHROPIC_API_KEY=[redacted]"},
		{"FIREWORKS_API_KEY=", "FIREWORKS_API_KEY=[redacted]"},
		{"GITHUB_TOKEN=", "GITHUB_TOKEN=[redacted]"},
		{"GH_TOKEN=", "GH_TOKEN=[redacted]"},
	}
	for _, r := range replacers {
		value = redactActivityPrefix(value, r.prefix, r.value)
	}
	if max > 0 && len(value) > max {
		value = truncateUTF8Prefix(value, max-3) + "..."
	}
	return value
}

func truncateResult(value string, max int) string {
	if max <= 0 || len(value) <= max {
		return value
	}
	return truncateUTF8Prefix(value, max) + "\n… (truncated)"
}

func truncateUTF8Prefix(value string, max int) string {
	end := max
	for end > 0 && (value[end]&0xc0) == 0x80 {
		end--
	}
	return value[:end]
}

func redactActivityPrefix(value, prefix, replacement string) string {
	offset := 0
	lowerPrefix := strings.ToLower(prefix)
	for offset < len(value) {
		idx := strings.Index(strings.ToLower(value[offset:]), lowerPrefix)
		if idx < 0 {
			break
		}
		start := offset + idx
		end := start + len(prefix)
		if end < len(value) && (value[end] == '"' || value[end] == '\'') {
			q := value[end]
			end++
			for end < len(value) && value[end] != q {
				end++
			}
			if end < len(value) {
				end++
			}
		} else {
			for end < len(value) && value[end] != ' ' && value[end] != '&' && value[end] != '"' && value[end] != '\'' {
				end++
			}
		}
		value = value[:start] + replacement + value[end:]
		offset = start + len(replacement)
	}
	return value
}

// gatewaySession is a long-lived connection to the OpenClaw gateway that
// maintains a single persistent agent session across all messages.
type gatewaySession struct {
	branches *branchReporter
	client   *gatewayClient

	sessionMu              sync.RWMutex
	sessionKey             string
	transcript             sessionTranscriptLog
	previousDigest         *types.SessionDigest
	previousTranscriptPath string

	connMu sync.Mutex
	conn   *websocket.Conn
	// sessionCancel stops the permanent read loop, and is called only when
	// startup abandons this session. A healthy session never cancels it: its
	// read loop is meant to live as long as the parent context. Holding the
	// func here rather than in a local also keeps go vet's lostcancel check
	// satisfied, since the success path deliberately does not call it.
	sessionCancel context.CancelFunc

	reconnectMu sync.Mutex

	// onSessionReplaced reports a reconnect that had to create a fresh session
	// and therefore lost the transcript. runHubLoop installs it for the active
	// hub connection; it is nil during startup and in focused tests.
	onSessionReplacedMu sync.Mutex
	onSessionReplaced   func(previousKey, interruptedMessageID string)

	// pending req/res tracking (reqID → response channel)
	pendMu  sync.Mutex
	pending map[string]chan gwFrame

	// in-flight message tracking (one at a time, serialised by sendMu)
	sendMu        sync.Mutex
	infMu         sync.RWMutex
	inFlight      *inFlightState
	turnMessageID string // hub input ID, protected by infMu

	// context usage (0-100), updated after each turn
	ctxMu        sync.RWMutex
	contextUsage int
	usage        gatewayUsage
	// cacheUsagePolledAt throttles the sessions.usage transcript scan.
	cacheUsagePolledAt time.Time
	// cacheUsagePollFailed lifts the throttle until a poll succeeds again.
	cacheUsagePollFailed bool

	// ready is true once the gateway session is established and ready for messages
	readyMu sync.RWMutex
	ready   bool

	// Session model intent (desired), what the gateway last accepted (applied)
	// and the generation of the last bridge-side fallback. Lock order:
	// reconnectMu → modelMu and sendMu → modelMu; never the reverse.
	modelMu       sync.Mutex
	desiredModel  string
	desiredGen    int64
	appliedModel  string
	appliedGen    int64
	fellBackGen   int64
	fellBackClass string
	// probe marks the first turn after a non-null patch; probeSeq numbers arms.
	probe    *modelProbe
	probeSeq uint64

	// lastSwitchDone closes when the latest session_model read from the hub has
	// been handled; turns read after it wait on it (conversation and control).
	switchMu       sync.Mutex
	lastSwitchDone chan struct{}

	onModelAckMu sync.Mutex
	onModelAck   func(types.SessionModelAck)
}

type gatewayUsage struct {
	sessionKey                             string
	inputTokens, outputTokens, totalTokens *int
	estimatedCostUSD                       *float64
	model                                  string
	modelProvider                          string
	// Session-cumulative cache tokens, only polled when the gateway cannot
	// price the model; see sessionCacheTokens.
	cacheReadTokens, cacheWriteTokens *int
}

// newGatewaySession creates a gatewaySession, establishes the gateway
// connection, resolves (or creates) the persistent session, subscribes,
// and starts the background read loop.
func newGatewaySession(ctx context.Context, client *gatewayClient, attemptTimeout time.Duration) (*gatewaySession, error) {
	gs := &gatewaySession{
		client:  client,
		pending: make(map[string]chan gwFrame),
	}
	gs.restoreModelState(loadBridgeModel())
	gs.onModelAck = client.onModelAck

	// The startup handshake must be bounded, but the read loop is permanent.
	// Keep their contexts separate: readLoop exits permanently when its context
	// is cancelled, while connect and initSession must time out so startup can
	// retry a wedged gateway.
	attemptCtx, cancelAttempt := context.WithTimeout(ctx, attemptTimeout)
	defer cancelAttempt()
	sessionCtx, cancelSession := context.WithCancel(ctx)
	gs.sessionCancel = cancelSession

	if err := gs.connect(attemptCtx); err != nil {
		gs.sessionCancel()
		return nil, err
	}

	// Start read loop BEFORE initSession — sendReq depends on the read loop
	// to dispatch responses; without it sendReq blocks forever.
	go gs.readLoop(sessionCtx)

	if err := gs.initSession(attemptCtx); err != nil {
		// Stop the discarded session before closing its connection. Otherwise its
		// read loop can treat the close as a gateway outage and reconnect itself.
		gs.sessionCancel()
		gs.conn.CloseNow()
		return nil, err
	}

	// Do not cancel sessionCtx here: it intentionally lives with the parent
	// context for the lifetime of a healthy gateway session.
	return gs, nil
}

// connect dials the gateway and stores the connection. Must be called with
// connMu unlocked.
func (gs *gatewaySession) connect(ctx context.Context) error {
	conn, err := gs.client.connectToGateway(ctx)
	if err != nil {
		return err
	}
	gs.connMu.Lock()
	gs.conn = conn
	gs.connMu.Unlock()
	return nil
}

func (gs *gatewaySession) setOnModelAck(fn func(types.SessionModelAck)) {
	gs.onModelAckMu.Lock()
	gs.onModelAck = fn
	gs.onModelAckMu.Unlock()
}

// reportModelAck delivers a bridge-initiated session_model_ack. Never call it
// while holding modelMu: the writer may block on the hub socket.
func (gs *gatewaySession) reportModelAck(ack types.SessionModelAck) {
	gs.onModelAckMu.Lock()
	fn := gs.onModelAck
	gs.onModelAckMu.Unlock()
	if fn != nil {
		fn(ack)
	}
}

// sessionModelAckWriter writes an ack through write, queueing it for replay
// on the next hub connection when the write fails.
func sessionModelAckWriter(queue *msgQueue, write func(hubMsg) error) func(types.SessionModelAck) {
	return func(ack types.SessionModelAck) {
		msg := hubMsg{Type: "session_model_ack", Payload: mustJSON(ack)}
		if write != nil {
			if err := write(msg); err == nil {
				return
			}
		}
		log.Printf("[session-model] hub unavailable, queuing %s ack for replay", ack.Source)
		queue.pushControl(msg)
	}
}

// restoreModelState loads persisted intent into memory before the first
// session is created or restored.
func (gs *gatewaySession) restoreModelState(state bridgeModelState) {
	gs.modelMu.Lock()
	defer gs.modelMu.Unlock()
	gs.desiredModel, gs.desiredGen = state.Model, state.Generation
	gs.appliedModel, gs.appliedGen = state.AppliedModel, state.AppliedGeneration
	gs.fellBackGen, gs.fellBackClass = state.FellBackGeneration, state.FellBackClass
}

var closedSwitchBarrier = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// switchBarrier returns the channel that closes once every session_model read
// so far has been handled.
func (gs *gatewaySession) switchBarrier() <-chan struct{} {
	gs.switchMu.Lock()
	defer gs.switchMu.Unlock()
	if gs.lastSwitchDone == nil {
		return closedSwitchBarrier
	}
	return gs.lastSwitchDone
}

// installSwitchBarrier chains a new switch after the previous one: the caller
// waits on prev before switching and closes done afterwards.
func (gs *gatewaySession) installSwitchBarrier() (prev <-chan struct{}, done chan struct{}) {
	gs.switchMu.Lock()
	defer gs.switchMu.Unlock()
	prev = gs.lastSwitchDone
	if prev == nil {
		prev = closedSwitchBarrier
	}
	done = make(chan struct{})
	gs.lastSwitchDone = done
	return prev, done
}

// sessionModelDeadline bounds handleSessionModel, below the hub's 30 s wait.
var sessionModelDeadline = 25 * time.Second

// sessionModelErrorMaxRunes caps gateway text carried in a session_model_ack.
const sessionModelErrorMaxRunes = 300

// modelProbe is armed by a successful non-null patch: a classified model error
// on the first turn that starts afterwards makes the bridge fall back.
type modelProbe struct {
	gen      int64
	model    string
	armedSeq uint64
}

// armProbeLocked arms the probe for gen/model. Caller holds modelMu.
func (gs *gatewaySession) armProbeLocked(gen int64, model string) {
	gs.probeSeq++
	gs.probe = &modelProbe{gen: gen, model: model, armedSeq: gs.probeSeq}
}

// turnInFlight reports whether a turn is running, so a patch applies from the
// next turn only.
func (gs *gatewaySession) turnInFlight() bool {
	gs.infMu.RLock()
	defer gs.infMu.RUnlock()
	return gs.inFlight != nil || gs.turnMessageID != ""
}

// waitReady polls IsReady until it is true or ctx ends.
func (gs *gatewaySession) waitReady(ctx context.Context) bool {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for !gs.IsReady() {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
	return true
}

// sessionModelPatchParams builds sessions.patch params; an empty model resets
// the session to the configured default (model:null).
func sessionModelPatchParams(key, model string) map[string]interface{} {
	params := map[string]interface{}{"key": key, "model": nil}
	if model != "" {
		params["model"] = model
	}
	return params
}

// isGatewayTransportError reports whether a failed gateway request never got a
// gateway answer: a write or read failure, the caller's deadline, or the
// gateway_disconnected frame synthesized by failPendingRequests.
func isGatewayTransportError(resp gwFrame, err error) bool {
	if err == nil {
		return false
	}
	return resp.Type == "" || (resp.Error != nil && resp.Error.Code == "gateway_disconnected")
}

// gatewayErrorText prefers the gateway's own message over the wrapped error.
func gatewayErrorText(resp gwFrame, err error) string {
	text := err.Error()
	if resp.Error != nil && resp.Error.Message != "" {
		text = resp.Error.Message
	}
	return truncateRunes(text, sessionModelErrorMaxRunes)
}

func truncateRunes(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// resolvedSessionModel extracts the model the gateway resolved from a
// sessions.patch response (display only).
func resolvedSessionModel(payload json.RawMessage) string {
	var res struct {
		Resolved struct {
			Model         string `json:"model"`
			ModelProvider string `json:"modelProvider"`
		} `json:"resolved"`
	}
	if json.Unmarshal(payload, &res) != nil {
		return ""
	}
	if res.Resolved.ModelProvider != "" && res.Resolved.Model != "" && !strings.Contains(res.Resolved.Model, "/") {
		return res.Resolved.ModelProvider + "/" + res.Resolved.Model
	}
	return res.Resolved.Model
}

// handleSessionModel applies a hub session_model request to the current
// session and returns the ack to write back. It persists the intent before
// patching so a session created later re-applies it. It holds reconnectMu so
// a reconnect cannot install a connection while the request is handled.
func (gs *gatewaySession) handleSessionModel(ctx context.Context, p types.SessionModelPayload) types.SessionModelAck {
	ctx, cancel := context.WithTimeout(ctx, sessionModelDeadline)
	defer cancel()
	ack := types.SessionModelAck{RequestID: p.RequestID, Source: types.SessionModelSourceRequest, Generation: p.Generation}
	model := ""
	if p.Model != nil {
		model = *p.Model
	}

	gs.waitReady(ctx)

	// A reconnect re-applies the intent on its new connection and only then
	// installs it; patching the old one meanwhile could fail and leave the
	// installed session on the older intent. Wait for the install instead.
	gs.reconnectMu.Lock()
	defer gs.reconnectMu.Unlock()
	gs.modelMu.Lock()
	if p.Model != nil && p.Generation <= gs.fellBackGen {
		// A re-send of an intent the bridge already fell back from must not
		// resurrect it; report the fallback so the hub can reconcile.
		ack.OK, ack.Status, ack.Generation = true, types.SessionModelStatusStale, gs.desiredGen
		ack.FellBack, ack.ErrorClass = true, gs.fellBackClass
		gs.modelMu.Unlock()
		return ack
	}
	if p.Generation < gs.desiredGen {
		ack.OK, ack.Status, ack.Generation = true, types.SessionModelStatusStale, gs.desiredGen
		gs.modelMu.Unlock()
		return ack
	}
	gs.desiredModel, gs.desiredGen = model, p.Generation
	gs.probe = nil
	gs.persistModelLocked()
	if !gs.IsReady() {
		gs.modelMu.Unlock()
		ack.Transient = true
		ack.Error = "gateway session not ready"
		return ack
	}
	pending := gs.turnInFlight()
	resp, err := gs.sendReq(ctx, "sessions.patch", sessionModelPatchParams(gs.getSessionKey(), model))
	if err != nil {
		ack.Error = gatewayErrorText(resp, err)
		if isGatewayTransportError(resp, err) {
			gs.modelMu.Unlock()
			ack.Transient = true
			return ack
		}
		gs.desiredModel, gs.desiredGen = gs.appliedModel, gs.appliedGen
		gs.persistModelLocked()
		gs.modelMu.Unlock()
		ack.ErrorClass = types.SessionModelErrorPatchRejected
		log.Printf("[session-model] gateway rejected model for generation %d", p.Generation)
		return ack
	}
	gs.appliedModel, gs.appliedGen = model, p.Generation
	if model != "" {
		gs.armProbeLocked(p.Generation, model)
	}
	gs.persistModelLocked()
	gs.modelMu.Unlock()

	go gs.refreshContextUsage(context.Background())
	ack.OK, ack.Status = true, types.SessionModelStatusApplied
	if pending {
		ack.Status = types.SessionModelStatusPending
	}
	ack.Model = resolvedSessionModel(resp.Payload)
	log.Printf("[session-model] %s generation %d (stage %q)", ack.Status, p.Generation, p.StageID)
	return ack
}

// reapplyModel patches the persisted intent onto a new or restored session
// before it serves a turn; send issues the request on the connection the
// session will use. Nothing is sent before the first session_model
// (generation 0). A failed re-apply never blocks the session.
func (gs *gatewaySession) reapplyModel(ctx context.Context, key string, send func(context.Context, string, interface{}) (gwFrame, error)) {
	gs.modelMu.Lock()
	if gs.desiredGen == 0 {
		gs.modelMu.Unlock()
		return
	}
	model, gen := gs.desiredModel, gs.desiredGen
	resp, err := send(ctx, "sessions.patch", sessionModelPatchParams(key, model))
	if err != nil {
		if isGatewayTransportError(resp, err) || model == "" {
			gs.modelMu.Unlock()
			log.Printf("[session-model] re-apply of generation %d not applied; kept for the next session event: %v", gen, err)
			return
		}
		// The gateway rejected the stage model: run this session on the
		// default and never resurrect the model at this generation.
		errText := gatewayErrorText(resp, err)
		if _, nullErr := send(ctx, "sessions.patch", sessionModelPatchParams(key, "")); nullErr != nil {
			log.Printf("[session-model] reset after rejected re-apply failed: %v", nullErr)
		}
		gs.desiredModel, gs.desiredGen = "", gen
		gs.appliedModel, gs.appliedGen = "", gen
		gs.fellBackGen, gs.fellBackClass = gen, types.SessionModelErrorPatchRejected
		gs.probe = nil
		gs.persistModelLocked()
		gs.modelMu.Unlock()
		log.Printf("[session-model] gateway rejected re-apply of generation %d; fell back to the default model", gen)
		gs.reportModelAck(types.SessionModelAck{
			Source:     types.SessionModelSourceReapply,
			Generation: gen,
			Status:     types.SessionModelStatusFellBack,
			FellBack:   true,
			ErrorClass: types.SessionModelErrorPatchRejected,
			Model:      model,
			Error:      errText,
		})
		return
	}
	gs.appliedModel, gs.appliedGen = model, gen
	if model != "" {
		gs.armProbeLocked(gen, model)
	}
	gs.persistModelLocked()
	gs.modelMu.Unlock()
	log.Printf("[session-model] re-applied generation %d", gen)
	gs.reportModelAck(types.SessionModelAck{
		Source:     types.SessionModelSourceReapply,
		Generation: gen,
		OK:         true,
		Status:     types.SessionModelStatusReapplied,
	})
}

// persistModelLocked writes the in-memory model state. Caller holds modelMu.
func (gs *gatewaySession) persistModelLocked() {
	saveBridgeModel(bridgeModelState{
		Model:              gs.desiredModel,
		Generation:         gs.desiredGen,
		AppliedModel:       gs.appliedModel,
		AppliedGeneration:  gs.appliedGen,
		FellBackGeneration: gs.fellBackGen,
		FellBackClass:      gs.fellBackClass,
	})
}

func (gs *gatewaySession) getSessionKey() string {
	gs.sessionMu.RLock()
	defer gs.sessionMu.RUnlock()
	return gs.sessionKey
}

func (gs *gatewaySession) setSessionKey(key string) {
	var oldKey string
	for {
		oldKey = gs.getSessionKey()
		previousPath := ""
		if oldKey != "" && oldKey != key {
			previousPath = resolveSessionTranscriptPath(oldKey)
		}
		gs.sessionMu.Lock()
		if gs.sessionKey != oldKey {
			gs.sessionMu.Unlock()
			continue // Resolve again if another rotation won during the file I/O.
		}
		if oldKey != "" && oldKey != key {
			gs.previousDigest = gs.transcript.snapshot()
			gs.previousTranscriptPath = previousPath
		}
		if oldKey != key {
			gs.transcript.reset(key)
		}
		gs.sessionKey = key
		gs.sessionMu.Unlock()
		break
	}

	if oldKey == "" || oldKey == key {
		return
	}
	gs.infMu.RLock()
	inf := gs.inFlight
	gs.infMu.RUnlock()
	if inf != nil {
		deliverInFlight(inf, agentResult{err: fmt.Errorf("gateway session key rotated")})
	}
}

func (gs *gatewaySession) setOnSessionReplaced(fn func(previousKey, interruptedMessageID string)) {
	gs.onSessionReplacedMu.Lock()
	gs.onSessionReplaced = fn
	gs.onSessionReplacedMu.Unlock()
}

func (gs *gatewaySession) notifySessionReplaced(previousKey, interruptedMessageID string) {
	gs.onSessionReplacedMu.Lock()
	fn := gs.onSessionReplaced
	gs.onSessionReplacedMu.Unlock()
	if fn != nil {
		fn(previousKey, interruptedMessageID)
	}
}

func (gs *gatewaySession) currentConn() *websocket.Conn {
	gs.connMu.Lock()
	defer gs.connMu.Unlock()
	return gs.conn
}

func (gs *gatewaySession) isCurrentConn(conn *websocket.Conn) bool {
	gs.connMu.Lock()
	defer gs.connMu.Unlock()
	return gs.conn == conn
}

// sendReq sends a gateway request and waits for the corresponding response.
func (gs *gatewaySession) sendReq(ctx context.Context, method string, params interface{}) (gwFrame, error) {
	return gs.sendReqVia(ctx, nil, method, params)
}

// sendReqVia is sendReq pinned to conn; a nil conn means the current one,
// resolved after the request is registered as pending.
func (gs *gatewaySession) sendReqVia(ctx context.Context, conn *websocket.Conn, method string, params interface{}) (gwFrame, error) {
	paramsJSON, _ := json.Marshal(params)
	reqID := randomID()
	ch := make(chan gwFrame, 1)

	gs.pendMu.Lock()
	gs.pending[reqID] = ch
	gs.pendMu.Unlock()

	if conn == nil {
		conn = gs.currentConn()
	}

	if err := wsjson.Write(ctx, conn, gwFrame{
		Type:   "req",
		ID:     reqID,
		Method: method,
		Params: paramsJSON,
	}); err != nil {
		gs.pendMu.Lock()
		delete(gs.pending, reqID)
		gs.pendMu.Unlock()
		return gwFrame{}, fmt.Errorf("%s write: %w", method, err)
	}

	select {
	case resp := <-ch:
		if !resp.OK {
			msg := "unknown"
			if resp.Error != nil {
				msg = resp.Error.Message
			}
			return resp, fmt.Errorf("%s failed: %s", method, msg)
		}
		return resp, nil
	case <-ctx.Done():
		gs.pendMu.Lock()
		delete(gs.pending, reqID)
		gs.pendMu.Unlock()
		return gwFrame{}, ctx.Err()
	}
}

func sendReqOnConn(ctx context.Context, conn *websocket.Conn, method string, params interface{}) (gwFrame, error) {
	paramsJSON, _ := json.Marshal(params)
	reqID := randomID()
	if err := wsjson.Write(ctx, conn, gwFrame{
		Type:   "req",
		ID:     reqID,
		Method: method,
		Params: paramsJSON,
	}); err != nil {
		return gwFrame{}, fmt.Errorf("%s write: %w", method, err)
	}
	for {
		var resp gwFrame
		if err := wsjson.Read(ctx, conn, &resp); err != nil {
			return gwFrame{}, fmt.Errorf("%s read response: %w", method, err)
		}
		if resp.Type != "res" || resp.ID != reqID {
			continue
		}
		if !resp.OK {
			msg := "unknown"
			if resp.Error != nil {
				msg = resp.Error.Message
			}
			return resp, fmt.Errorf("%s failed: %s", method, msg)
		}
		return resp, nil
	}
}

func (gs *gatewaySession) failPendingRequests(err error) {
	gs.pendMu.Lock()
	pending := gs.pending
	gs.pending = make(map[string]chan gwFrame)
	gs.pendMu.Unlock()

	for id, ch := range pending {
		ch <- gwFrame{
			Type: "res",
			ID:   id,
			Error: &gwError{
				Code:    "gateway_disconnected",
				Message: err.Error(),
			},
		}
	}
}

// initSession resolves the persistent session key (loading from disk and
// verifying, or creating a new one) and subscribes to it.
func (gs *gatewaySession) initSession(ctx context.Context) error {
	// Try to restore an existing session
	if key := loadBridgeSession(); key != "" {
		_, err := gs.sendReq(ctx, "sessions.get", map[string]string{"key": key})
		if err == nil {
			log.Printf("[session] restored existing session: %s", key)
			gs.setSessionKey(key)
			gs.reapplyModel(ctx, key, gs.sendReq)
			if err := gs.subscribe(ctx); err != nil {
				return err
			}
			gs.setReady()
			return nil
		}
		log.Printf("[session] saved session not found (%v), creating new one", err)
	}

	// Create a new session
	resp, err := gs.sendReq(ctx, "sessions.create", map[string]string{"agentId": "main"})
	if err != nil {
		return fmt.Errorf("sessions.create: %w", err)
	}
	var payload struct {
		Key string `json:"key"`
	}
	json.Unmarshal(resp.Payload, &payload)
	if payload.Key == "" {
		return fmt.Errorf("sessions.create returned empty key")
	}
	gs.setSessionKey(payload.Key)
	saveBridgeSession(payload.Key)
	log.Printf("[session] created new session: %s", gs.getSessionKey())
	gs.reapplyModel(ctx, payload.Key, gs.sendReq)

	if err := gs.subscribe(ctx); err != nil {
		return err
	}
	gs.setReady()
	return nil
}

// subscribe registers for events on the current session key.
func (gs *gatewaySession) subscribe(ctx context.Context) error {
	if err := subscribeSessionEvents(ctx, gs.sendReq); err != nil {
		return err
	}
	log.Printf("[session] subscribed to session events")
	return nil
}

func (gs *gatewaySession) subscribeOnConn(ctx context.Context, conn *websocket.Conn) error {
	if err := subscribeSessionEvents(ctx, func(callCtx context.Context, method string, params interface{}) (gwFrame, error) {
		return sendReqOnConn(callCtx, conn, method, params)
	}); err != nil {
		return err
	}
	log.Printf("[session] subscribed to session events")
	return nil
}

// subscribeSessionEvents subscribes the connection to session events.
// OpenClaw 2026.9.x validates sessions.subscribe params against the
// sessions.list schema (a closed object with no sessionKey property) and
// subscribes the whole connection; empty params subscribe without requesting a
// list snapshot. Foreign-session events are filtered by key in the read loop.
func subscribeSessionEvents(ctx context.Context, sendReq func(context.Context, string, interface{}) (gwFrame, error)) error {
	if _, err := sendReq(ctx, "sessions.subscribe", map[string]string{}); err != nil {
		return fmt.Errorf("sessions.subscribe: %w", err)
	}
	return nil
}

func (gs *gatewaySession) createFreshSessionOnConn(ctx context.Context, conn *websocket.Conn, reason string) error {
	log.Printf("[session] creating fresh session after %s", reason)
	resp, err := sendReqOnConn(ctx, conn, "sessions.create", map[string]string{"agentId": "main"})
	if err != nil {
		return fmt.Errorf("sessions.create: %w", err)
	}
	var payload struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(resp.Payload, &payload)
	if payload.Key == "" {
		return fmt.Errorf("sessions.create returned empty key")
	}
	gs.setSessionKey(payload.Key)
	saveBridgeSession(payload.Key)
	gs.reapplyModel(ctx, payload.Key, func(callCtx context.Context, method string, params interface{}) (gwFrame, error) {
		return sendReqOnConn(callCtx, conn, method, params)
	})
	if err := gs.subscribeOnConn(ctx, conn); err != nil {
		return err
	}
	gs.ctxMu.Lock()
	gs.contextUsage = 0
	gs.ctxMu.Unlock()
	log.Printf("[session] recovered with fresh session: %s", gs.getSessionKey())
	return nil
}

func (gs *gatewaySession) reconnectGateway(ctx context.Context, expectedOld *websocket.Conn) (reconnected bool, replacedSession bool, previousKey string, err error) {
	gs.reconnectMu.Lock()
	defer gs.reconnectMu.Unlock()

	if expectedOld != nil && !gs.isCurrentConn(expectedOld) {
		return false, false, "", nil
	}

	conn, err := gs.client.connectToGateway(ctx)
	if err != nil {
		return false, false, "", err
	}
	installed := false
	defer func() {
		if !installed {
			conn.CloseNow()
		}
	}()

	previousKey = gs.getSessionKey()
	createdFresh := false
	if gs.getSessionKey() != "" {
		if err := gs.subscribeOnConn(ctx, conn); err == nil {
			createdFresh = false
			// Same key on a new connection: re-assert the intent before the
			// connection is installed and serves a turn.
			gs.reapplyModel(ctx, previousKey, func(callCtx context.Context, method string, params interface{}) (gwFrame, error) {
				return sendReqOnConn(callCtx, conn, method, params)
			})
		} else {
			log.Printf("[gateway] re-subscribe failed after reconnect: %v", err)
			if !isMissingGatewaySessionError(err) {
				return false, false, "", err
			}
			if err := gs.createFreshSessionOnConn(ctx, conn, "gateway reconnect"); err != nil {
				return false, false, "", err
			}
			createdFresh = true
		}
	} else {
		if err := gs.createFreshSessionOnConn(ctx, conn, "gateway reconnect"); err != nil {
			return false, false, "", err
		}
		createdFresh = true
	}

	if expectedOld != nil && !gs.isCurrentConn(expectedOld) {
		return false, false, "", nil
	}
	gs.failPendingRequests(fmt.Errorf("gateway disconnected"))
	gs.connMu.Lock()
	old := gs.conn
	gs.conn = conn
	gs.connMu.Unlock()
	installed = true
	if old != nil && old != conn {
		old.CloseNow()
	}
	if createdFresh {
		gs.setReady()
	}
	return true, createdFresh, previousKey, nil
}

func (gs *gatewaySession) reconnectGatewayWithTimeout(ctx context.Context, expectedOld *websocket.Conn, timeout time.Duration) (reconnected bool, replacedSession bool, previousKey string, err error) {
	reconnectCtx, cancel := context.WithTimeout(ctx, timeout)
	reconnected, replacedSession, previousKey, err = gs.reconnectGateway(reconnectCtx, expectedOld)
	cancel()
	return reconnected, replacedSession, previousKey, err
}

func (gs *gatewaySession) deliverLifecycleError(inf *inFlightState, sessionKey, message string) {
	// NEXT-1294: OpenClaw 2026.9.4's handleAgentEnd (lifecycle handler in
	// dist/builtin-openclaw-*.mjs) emits a sanitized lifecycle data.error and
	// keeps the raw provider text only on the failed assistant transcript
	// message, which AgentSession persists on message_end before agent_end is
	// processed. chat.history cannot recover it: its display projection
	// (projectEmptyAssistantErrorMessages / sanitizeAssistantErrorDisplayMessage
	// in session-transcript-readers-*.mjs) deletes errorMessage. sessions.get
	// (sessions-read-*.mjs) returns readRecentSessionMessagesWithStatsAsync
	// records through projectTranscriptEntryMessage, i.e. the raw transcript
	// message with stopReason and errorMessage intact, and the bridge already
	// uses it as its session probe. Query it off the read-loop goroutine (which
	// must remain free to dispatch the RPC response) and preserve the old error
	// unchanged if the best-effort lookup fails.
	if strings.Contains(strings.ToLower(message), "agent run failed") {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		response, err := gs.sendReq(ctx, "sessions.get", map[string]interface{}{
			"key":   sessionKey,
			"limit": 10,
		})
		cancel()
		if err != nil {
			log.Printf("[gateway] sessions.get after lifecycle error: %v", err)
		} else {
			message = appendLifecycleErrorCause(message, lastAssistantErrorMessage(response.Payload))
		}
	}
	// The lookup can outlive the turn (turn deadline, session rotation). Its
	// terminal result was already reported then, so emitting a session_error
	// activity now would mark an idle claw busy on the hub.
	gs.infMu.RLock()
	current := gs.inFlight == inf
	gs.infMu.RUnlock()
	if !current {
		log.Printf("[gateway] agent turn error after the turn ended, dropped: %s", message)
		return
	}
	log.Printf("[gateway] agent turn error: %s", message)
	inf.transcriptOnce.Do(func() { gs.transcript.noteAssistant(inf.assistantText()) })
	inf.emitActivity(cleanAgentActivity(agentActivity{Kind: "session_error", Stream: "lifecycle", Phase: "error", Error: message}))
	deliverInFlight(inf, agentResult{err: fmt.Errorf("%s", message)})
}

func (gs *gatewaySession) handleFinalChatEvent(payload json.RawMessage) {
	var chatPayload struct {
		SessionKey string `json:"sessionKey"`
		State      string `json:"state"`
		Message    struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(payload, &chatPayload) != nil || chatPayload.SessionKey != gs.getSessionKey() || chatPayload.State != "final" || chatPayload.Message.Role != "assistant" {
		return
	}
	reply := chatMessageText(chatPayload.Message.Content)
	if reply == "" {
		return
	}
	gs.infMu.RLock()
	inf := gs.inFlight
	gs.infMu.RUnlock()
	if inf == nil || !inf.slashCommand {
		return
	}

	// NEXT-1294: command replies such as /new and /reset finish through the
	// chat stream without starting an agent run, so no lifecycle end follows.
	// OpenClaw chat-send-agent-dispatch.ts startChatDispatch finalizes dispatched
	// slash-command replies with chat state=final. Treat that signal as terminal
	// only for an in-flight slash command; ordinary turns continue to use the
	// agent lifecycle signal.
	log.Printf("[gateway] slash command complete from final chat reply")
	deliverInFlight(inf, agentResult{text: reply})
}

// readLoop reads frames from the gateway forever, dispatching responses to
// pending channels and agent events to the in-flight handler.
// When the connection drops it reconnects and re-subscribes.
func (gs *gatewaySession) readLoop(ctx context.Context) {
	for {
		gs.connMu.Lock()
		conn := gs.conn
		gs.connMu.Unlock()

		var frame gwFrame
		if err := wsjson.Read(ctx, conn, &frame); err != nil {
			if ctx.Err() != nil {
				return // shutting down
			}
			if !gs.isCurrentConn(conn) {
				continue
			}
			log.Printf("[gateway] read error: %v — reconnecting", err)

			// Capture identity before failing the turn: its reply may start the next input.
			gs.infMu.RLock()
			interruptedMessageID := gs.turnMessageID
			inf := gs.inFlight
			gs.infMu.RUnlock()
			gs.failPendingRequests(fmt.Errorf("gateway disconnected"))
			// Only a turn bound to the failed connection was interrupted. One
			// registered before a reconnect but sent after it goes out on its
			// own (now closed) connection and is retried by SendMessage.
			if inf != nil && inf.conn == conn {
				// A lifecycle error that already arrived owns the turn's result
				// (NEXT-1294): its transcript lookup fails fast on this
				// disconnect and delivers the original error, so a needs-human
				// failure is not reported as a recoverable gateway drop.
				inf.mu.Lock()
				lifecycleErrorPending := inf.lifecycleErrorPending
				inf.mu.Unlock()
				if !lifecycleErrorPending {
					deliverInFlight(inf, agentResult{err: fmt.Errorf("gateway disconnected")})
				}
			}
			if gs.client == nil {
				return
			}

			for {
				if ctx.Err() != nil {
					return
				}
				if !gs.isCurrentConn(conn) {
					break
				}
				_, replacedSession, previousKey, err := gs.reconnectGatewayWithTimeout(ctx, conn, gatewayReconnectTimeout)
				if err != nil {
					if !gs.isCurrentConn(conn) {
						break
					}
					log.Printf("[gateway] reconnect failed: %v — retrying in 5s", err)
					time.Sleep(5 * time.Second)
					continue
				}
				if replacedSession {
					gs.notifySessionReplaced(previousKey, interruptedMessageID)
				}
				log.Printf("[gateway] reconnected and re-subscribed")
				break
			}
			continue
		}

		switch frame.Type {
		case "res":
			gs.pendMu.Lock()
			ch, ok := gs.pending[frame.ID]
			if ok {
				delete(gs.pending, frame.ID)
			}
			gs.pendMu.Unlock()
			if ok {
				ch <- frame
			}

		case "event":
			if frame.Event == "chat" {
				gs.handleFinalChatEvent(frame.Payload)
				continue
			}
			if frame.Event != "agent" {
				continue
			}
			var agentPayload struct {
				Stream     string `json:"stream"`
				SessionKey string `json:"sessionKey"`
				Data       struct {
					Delta   string `json:"delta"`
					Phase   string `json:"phase"`
					Error   string `json:"error"`
					Message string `json:"message"`
					Tool    string `json:"tool"`
					Name    string `json:"name"`
					Command string `json:"command"`
					Path    string `json:"path"`
					URL     string `json:"url"`
					URI     string `json:"uri"`
					Meta    string `json:"meta"`
					Status  string `json:"status"`
				} `json:"data"`
			}
			if err := json.Unmarshal(frame.Payload, &agentPayload); err != nil {
				continue
			}
			if agentPayload.SessionKey != gs.getSessionKey() {
				// Avoid unmarshalling every foreign frame once the diagnostic cap is
				// exhausted; this branch can be hit at high volume.
				if takeDiagnosticSlot(&foreignSessionDiagnosticCount) {
					var rawAgentPayload struct {
						Data map[string]interface{} `json:"data"`
					}
					_ = json.Unmarshal(frame.Payload, &rawAgentPayload)
					log.Printf("claw-bridge: foreign-session event key=%s stream=%s tool=%s phase=%s keys=%s",
						sanitizeActivityText(agentPayload.SessionKey),
						sanitizeActivityText(agentPayload.Stream),
						sanitizeActivityText(firstNonEmpty(agentPayload.Data.Tool, agentPayload.Data.Name)),
						sanitizeActivityText(agentPayload.Data.Phase),
						strings.Join(sortedMapKeys(rawAgentPayload.Data), ","))
				}
				continue
			}
			var rawAgentPayload struct {
				Data map[string]interface{} `json:"data"`
			}
			_ = json.Unmarshal(frame.Payload, &rawAgentPayload)

			gs.infMu.RLock()
			inf := gs.inFlight
			gs.infMu.RUnlock()
			if inf == nil {
				continue
			}

			if agentPayload.Stream == "assistant" && agentPayload.Data.Delta != "" {
				inf.textMu.Lock()
				inf.fullText.WriteString(agentPayload.Data.Delta)
				inf.textMu.Unlock()
				inf.noteAssistantChunk()
				if inf.onChunk != nil {
					inf.onChunk(agentPayload.Data.Delta)
				}
			} else if agentPayload.Stream != "assistant" && agentPayload.Stream != "lifecycle" {
				tool := agentPayload.Data.Tool
				if tool == "" {
					tool = agentPayload.Data.Name
				}
				kind := "activity"
				switch {
				case tool != "":
					kind = "tool"
				case strings.Contains(agentPayload.Stream, "tool"):
					kind = "tool"
				case strings.Contains(agentPayload.Stream, "diagnostic"):
					kind = "diagnostic"
				}
				command := firstNonEmpty(
					agentPayload.Data.Command,
					nestedString(rawAgentPayload.Data, "command", "cmd", "shell_command", "shellCommand", "script", "argv", "input"),
				)
				path := firstNonEmpty(agentPayload.Data.Path, nestedString(rawAgentPayload.Data, "path", "file", "filename"))
				url := firstNonEmpty(agentPayload.Data.URL, agentPayload.Data.URI, nestedString(rawAgentPayload.Data, "url", "uri"))
				meta := firstNonEmpty(agentPayload.Data.Meta, nestedString(rawAgentPayload.Data, "meta"))
				command, path, url, detail := resolveToolActivityDetail(tool, command, path, url, meta, rawAgentPayload.Data)
				subagentName, subagentType, subagentModel, subagentPrompt := resolveSubagentFields(tool, agentPayload.Data.Phase, rawAgentPayload.Data)
				activity := agentActivity{
					Kind:           kind,
					Stream:         agentPayload.Stream,
					Phase:          agentPayload.Data.Phase,
					Tool:           tool,
					Detail:         detail,
					Command:        command,
					Path:           path,
					URL:            url,
					Message:        firstNonEmpty(agentPayload.Data.Message, agentPayload.Data.Status),
					Error:          agentPayload.Data.Error,
					CallID:         toolCallID(rawAgentPayload.Data),
					SubagentName:   subagentName,
					SubagentType:   subagentType,
					SubagentModel:  subagentModel,
					SubagentPrompt: subagentPrompt,
				}
				// Outcome fields exist only once the call finished. Scraping them
				// from start events would surface tool *inputs* (e.g. a Write's
				// file content under data.input.content) as the call's result.
				if isToolTerminalPhase(activity.Phase) {
					activity.ExitCode = nestedExitCode(rawAgentPayload.Data, "exit_code", "exitCode", "status_code")
					activity.Result = nestedString(rawAgentPayload.Data, "result", "output", "stdout", "content", "text")
				}
				inf.resolveToolCall(&activity, time.Now())
				// The digest applies its own stricter redaction; feeding it the
				// feed-sanitized text would hide where a quoted secret starts.
				rawActivity := activity
				activity = cleanAgentActivity(activity)
				if kind == "tool" && activity.Command == "" && activity.Path == "" && activity.URL == "" && activity.Detail == "" {
					logMissingToolActivityDetail(agentPayload.Stream, activity.Phase, activity.Tool, rawAgentPayload.Data)
				}
				if isSubagentTool(activity.Tool) && takeDiagnosticSlot(&taskPayloadDiagnosticCount) {
					log.Printf("[agent-activity] task payload stream=%s phase=%s tool=%s keys=%s payload=%s",
						sanitizeActivityText(agentPayload.Stream), sanitizeActivityText(activity.Phase),
						sanitizeActivityText(activity.Tool), strings.Join(sortedMapKeys(rawAgentPayload.Data), ","),
						summarizeActivityPayload(rawAgentPayload.Data))
				}
				inf.noteActivity(activity)
				gs.transcript.noteTool(rawActivity)
				inf.emitActivity(activity)
			}
			if agentPayload.Stream == "lifecycle" {
				switch agentPayload.Data.Phase {
				case "end":
					livenessState, _ := rawAgentPayload.Data["livenessState"].(string)
					stopReason, _ := rawAgentPayload.Data["stopReason"].(string)
					aborted, _ := rawAgentPayload.Data["aborted"].(bool)
					undeliverable := undeliverableTurnReason(livenessState, stopReason, aborted)
					if undeliverable != "" {
						log.Printf("[gateway] %s", undeliverable)
					} else {
						log.Printf("[gateway] agent turn complete")
					}
					inf.transcriptOnce.Do(func() { gs.transcript.noteAssistant(inf.assistantText()) })
					deliverInFlight(inf, agentResult{text: strings.TrimSpace(inf.assistantText()), undeliverable: undeliverable})
				case "error":
					msg := agentPayload.Data.Error
					if msg == "" {
						msg = agentPayload.Data.Message
					}
					if msg == "" {
						msg = "agent lifecycle error"
					}
					inf.mu.Lock()
					inf.lifecycleErrorPending = true
					inf.mu.Unlock()
					go gs.deliverLifecycleError(inf, agentPayload.SessionKey, msg)
				}
			}
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func takeDiagnosticSlot(counter *atomic.Int64) bool {
	for {
		current := counter.Load()
		if current >= 20 {
			return false
		}
		if counter.CompareAndSwap(current, current+1) {
			return true
		}
	}
}

func isSubagentTool(tool string) bool {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "task", "agent", "subagent":
		return true
	}
	return false
}

// resolveSubagentFields extracts the subagent's *inputs* (name, type, model,
// prompt). Terminal events carry the call's outcome in generic fields such as
// data.message or data.title, so on those phases only keys that unambiguously
// name an input are consulted — otherwise a status line like "Task completed"
// would be stored and rendered as the prompt given to the subagent.
func resolveSubagentFields(tool, phase string, data map[string]interface{}) (name, subType, model, prompt string) {
	if !isSubagentTool(tool) {
		return "", "", "", ""
	}
	nameKeys := []string{"description", "title", "label", "name"}
	promptKeys := []string{"prompt", "instructions", "task", "message"}
	if isToolTerminalPhase(phase) {
		nameKeys = []string{"description"}
		promptKeys = []string{"prompt", "instructions"}
	}
	name = resolveSubagentField(tool, data, nameKeys)
	prompt = resolveSubagentField(tool, data, promptKeys)
	subType = nestedString(data, "subagent_type", "subagentType", "agent_type", "agentType")
	model = nestedString(data, "model", "model_id", "modelId")
	return name, subType, model, prompt
}

// resolveSubagentField consults the candidate keys one at a time so a key
// holding only the generic tool name ("Task") is skipped instead of discarding
// the real value carried by a later key or a nested container. Passing all keys
// to nestedString at once would let a generic top-level field (data.message)
// shadow the real value nested in data.input.
func resolveSubagentField(tool string, data map[string]interface{}, keys []string) string {
	for _, key := range keys {
		candidate := nestedString(data, key)
		if candidate == "" || strings.EqualFold(strings.TrimSpace(candidate), strings.TrimSpace(tool)) {
			continue
		}
		return candidate
	}
	return ""
}

func resolveToolActivityDetail(tool, command, path, url, meta string, data map[string]interface{}) (string, string, string, string) {
	detail := nestedString(data, "title", "summary", "description", "label", "display", "display_name", "displayName", "text")
	cleanTool := strings.ToLower(strings.TrimSpace(tool))
	cleanMeta := strings.TrimSpace(meta)
	if cleanMeta == "" {
		return command, path, url, detail
	}
	switch cleanTool {
	case "exec", "bash":
		if command == "" {
			command = cleanMeta
		}
	case "read", "write", "edit", "attach", "memory_get":
		if path == "" {
			path = cleanMeta
		}
	case "web_fetch", "browser":
		if url == "" && looksLikeURL(cleanMeta) {
			url = cleanMeta
		} else if detail == "" {
			detail = cleanMeta
		}
	default:
		if detail == "" {
			detail = cleanMeta
		}
	}
	return command, path, url, detail
}

func looksLikeURL(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://")
}

func logMissingToolActivityDetail(stream, phase, tool string, data map[string]interface{}) {
	log.Printf(
		"[agent-activity] missing tool detail stream=%s phase=%s tool=%s keys=%s payload=%s",
		sanitizeActivityText(stream),
		sanitizeActivityText(phase),
		sanitizeActivityText(tool),
		strings.Join(sortedMapKeys(data), ","),
		summarizeActivityPayload(data),
	)
}

func sortedMapKeys(data map[string]interface{}) []string {
	if len(data) == 0 {
		return nil
	}
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, sanitizeActivityText(key))
	}
	sort.Strings(keys)
	return keys
}

func summarizeActivityPayload(data map[string]interface{}) string {
	if len(data) == 0 {
		return "{}"
	}
	cleaned := sanitizeActivityPayloadValue(data, 0)
	bytes, err := json.Marshal(cleaned)
	if err != nil {
		return "{}"
	}
	return sanitizeActivityText(string(bytes))
}

func sanitizeActivityPayloadValue(value interface{}, depth int) interface{} {
	if depth > 2 {
		return "[nested]"
	}
	switch typed := value.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(typed))
		for key, child := range typed {
			out[key] = sanitizeActivityPayloadValue(child, depth+1)
		}
		return out
	case []interface{}:
		limit := len(typed)
		if limit > 4 {
			limit = 4
		}
		out := make([]interface{}, 0, limit)
		for _, child := range typed[:limit] {
			out = append(out, sanitizeActivityPayloadValue(child, depth+1))
		}
		if len(typed) > limit {
			out = append(out, fmt.Sprintf("... %d more", len(typed)-limit))
		}
		return out
	case string:
		return sanitizeActivityText(typed)
	default:
		return typed
	}
}

// toolCallID extracts the gateway's tool-call correlation ID. Deliberately
// narrow: only explicit call-ID keys at the top level, plus the ID of a
// tool_call/call object. The generic nestedString recursion is not used here —
// it would happily pick up entity IDs from tool *arguments* (data.input.id),
// which unpairs starts from terminals and cross-pairs unrelated calls.
func toolCallID(data map[string]interface{}) string {
	callIDKeys := []string{"call_id", "callId", "tool_use_id", "toolCallId", "toolUseId"}
	stringAt := func(m map[string]interface{}, keys ...string) string {
		for _, key := range keys {
			if s, ok := m[key].(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					return s
				}
			}
		}
		return ""
	}
	if len(data) == 0 {
		return ""
	}
	if id := stringAt(data, callIDKeys...); id != "" {
		return id
	}
	for _, containerKey := range []string{"tool_call", "toolCall", "call"} {
		if m, ok := data[containerKey].(map[string]interface{}); ok {
			if id := stringAt(m, append(callIDKeys, "id")...); id != "" {
				return id
			}
		}
	}
	return ""
}

func nestedString(data map[string]interface{}, keys ...string) string {
	if len(data) == 0 {
		return ""
	}
	for _, key := range keys {
		if value := nestedValueString(data[key], keys...); value != "" {
			return value
		}
	}
	for _, containerKey := range []string{"raw_params", "params", "input", "arguments", "args", "request", "item", "tool_call", "toolCall", "call", "details", "metadata", "payload"} {
		if value := nestedContainerString(data[containerKey], keys...); value != "" {
			return value
		}
	}
	return ""
}

func nestedExitCode(data map[string]interface{}, keys ...string) *int {
	if len(data) == 0 {
		return nil
	}
	for _, key := range keys {
		if code, ok := exitCodeValue(data[key]); ok {
			return &code
		}
	}
	for _, containerKey := range []string{"raw_params", "params", "input", "arguments", "args", "request", "item", "tool_call", "toolCall", "call", "details", "metadata", "payload"} {
		if code := nestedExitCodeContainer(data[containerKey], keys...); code != nil {
			return code
		}
	}
	return nil
}

func nestedExitCodeContainer(value interface{}, keys ...string) *int {
	switch typed := value.(type) {
	case map[string]interface{}:
		return nestedExitCode(typed, keys...)
	case []interface{}:
		for _, item := range typed {
			if code := nestedExitCodeContainer(item, keys...); code != nil {
				return code
			}
		}
	}
	return nil
}

func exitCodeValue(value interface{}) (int, bool) {
	switch typed := value.(type) {
	case float64:
		return int(typed), typed == float64(int(typed))
	case json.Number:
		code, err := strconv.Atoi(string(typed))
		return code, err == nil
	case string:
		code, err := strconv.Atoi(strings.TrimSpace(typed))
		return code, err == nil
	case int:
		return typed, true
	}
	return 0, false
}

func nestedContainerString(value interface{}, keys ...string) string {
	switch typed := value.(type) {
	case map[string]interface{}:
		return nestedString(typed, keys...)
	case []interface{}:
		for _, item := range typed {
			if value := nestedContainerString(item, keys...); value != "" {
				return value
			}
		}
	case string:
		trimmed := strings.TrimSpace(typed)
		if strings.HasPrefix(trimmed, "{") {
			var nested map[string]interface{}
			if err := json.Unmarshal([]byte(trimmed), &nested); err == nil {
				return nestedString(nested, keys...)
			}
		}
		if strings.HasPrefix(trimmed, "[") {
			var nested []interface{}
			if err := json.Unmarshal([]byte(trimmed), &nested); err == nil {
				return nestedContainerString(nested, keys...)
			}
		}
	}
	return ""
}

func nestedValueString(value interface{}, keys ...string) string {
	switch typed := value.(type) {
	case map[string]interface{}:
		return nestedString(typed, keys...)
	case []interface{}:
		var parts []string
		for _, item := range typed {
			if value := nestedValueString(item, keys...); value != "" {
				parts = append(parts, value)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, " ")
		}
	case string:
		trimmed := strings.TrimSpace(typed)
		if strings.HasPrefix(trimmed, "{") {
			var nested map[string]interface{}
			if err := json.Unmarshal([]byte(trimmed), &nested); err == nil {
				if value := nestedString(nested, keys...); value != "" {
					return value
				}
			}
		}
		if strings.HasPrefix(trimmed, "[") {
			var nested []interface{}
			if err := json.Unmarshal([]byte(trimmed), &nested); err == nil {
				if value := nestedValueString(nested, keys...); value != "" {
					return value
				}
			}
		}
		return trimmed
	}
	return stringFromUnknown(value)
}

func stringFromUnknown(value interface{}) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case []interface{}:
		var parts []string
		for _, item := range typed {
			if value := stringFromUnknown(item); value != "" {
				parts = append(parts, value)
			}
		}
		return strings.TrimSpace(strings.Join(parts, " "))
	default:
		return ""
	}
}

// refreshContextUsage polls sessions.describe and updates contextUsage.
func (gs *gatewaySession) refreshContextUsage(ctx context.Context) {
	pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	// Capture the key once so the stored snapshot is attributed to the session
	// we actually described, even if the session rotates while we wait.
	sessionKey := gs.getSessionKey()
	resp, err := gs.sendReq(pollCtx, "sessions.describe", map[string]string{"key": sessionKey})
	if err != nil {
		log.Printf("[session] sessions.describe for context usage: %v", err)
		return
	}
	var payload struct {
		Session struct {
			InputTokens      *int     `json:"inputTokens"`
			OutputTokens     *int     `json:"outputTokens"`
			TotalTokens      *int     `json:"totalTokens"`
			EstimatedCostUSD *float64 `json:"estimatedCostUsd"`
			Model            string   `json:"model"`
			ModelProvider    string   `json:"modelProvider"`
			ContextTokens    int      `json:"contextTokens"`
		} `json:"session"`
	}
	if err := json.Unmarshal(resp.Payload, &payload); err != nil {
		log.Printf("[session] unmarshal sessions.describe response: %v", err)
		return
	}
	usage := gatewayUsage{sessionKey: sessionKey, inputTokens: payload.Session.InputTokens, outputTokens: payload.Session.OutputTokens, totalTokens: payload.Session.TotalTokens, estimatedCostUSD: payload.Session.EstimatedCostUSD, model: payload.Session.Model, modelProvider: payload.Session.ModelProvider}
	gs.ctxMu.Lock()
	prev := gs.usage
	gs.ctxMu.Unlock()
	if usage.needsCacheTokens(prev) {
		usage.cacheReadTokens, usage.cacheWriteTokens = gs.sessionCacheTokens(ctx, sessionKey, usage.newTurnSince(prev))
	}
	gs.ctxMu.Lock()
	if gs.usage.sessionKey == usage.sessionKey {
		// Concurrent refreshes can finish out of order; cache counters are
		// cumulative, so never publish a lower value for the same session.
		usage.cacheReadTokens = maxIntPtr(gs.usage.cacheReadTokens, usage.cacheReadTokens)
		usage.cacheWriteTokens = maxIntPtr(gs.usage.cacheWriteTokens, usage.cacheWriteTokens)
	}
	gs.usage = usage
	if payload.Session.ContextTokens > 0 && payload.Session.TotalTokens != nil {
		usage := *payload.Session.TotalTokens * 100 / payload.Session.ContextTokens
		if usage > 100 {
			usage = 100
		}
		gs.contextUsage = usage
	}
	gs.ctxMu.Unlock()
}

// needsCacheTokens reports whether to poll sessions.usage. Polling continues
// once a session has counters: a gateway-priced turn still advances the
// cumulative cache, and the hub must baseline it instead of charging it later.
func (u gatewayUsage) needsCacheTokens(prev gatewayUsage) bool {
	hasCounters := prev.sessionKey == u.sessionKey && (prev.cacheReadTokens != nil || prev.cacheWriteTokens != nil)
	return u.gatewayCostUnknown() || hasCounters
}

// newTurnSince reports a completed reply: OpenClaw overwrites the session's
// input/output totals with each run's own.
func (u gatewayUsage) newTurnSince(prev gatewayUsage) bool {
	return prev.sessionKey != u.sessionKey || !equalIntPtr(prev.inputTokens, u.inputTokens) || !equalIntPtr(prev.outputTokens, u.outputTokens)
}

func equalIntPtr(a, b *int) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

// gatewayCostUnknown reports a session that used tokens but has no gateway
// cost: OpenClaw reports $0 (or nothing) for models outside its price catalog.
func (u gatewayUsage) gatewayCostUnknown() bool {
	used := (u.inputTokens != nil && *u.inputTokens > 0) || (u.outputTokens != nil && *u.outputTokens > 0)
	return used && (u.estimatedCostUSD == nil || *u.estimatedCostUSD == 0)
}

const sessionCacheUsagePollInterval = time.Minute

// sessionCacheTokens returns the session's cumulative cache read/write tokens
// from sessions.usage, which sessions.describe omits. The hub needs them to
// price models the gateway cannot. sessions.usage scans transcripts, so it is
// polled at most once per sessionCacheUsagePollInterval; between polls, and
// when a poll fails, the last values for the same session are reused.
func (gs *gatewaySession) sessionCacheTokens(ctx context.Context, sessionKey string, newTurn bool) (read, write *int) {
	gs.ctxMu.Lock()
	last := gs.usage
	sameSession := last.sessionKey == sessionKey
	if !sameSession {
		last = gatewayUsage{}
	}
	// A new turn always polls: its counters must land with the turn that spent
	// them, or the next differently-priced turn would absorb them.
	if sameSession && !newTurn && !gs.cacheUsagePollFailed && time.Since(gs.cacheUsagePolledAt) < sessionCacheUsagePollInterval {
		gs.ctxMu.Unlock()
		return last.cacheReadTokens, last.cacheWriteTokens
	}
	gs.ctxMu.Unlock()

	// A failed poll is retried on the next refresh, even inside the window of
	// an earlier success, while the turn that spent the cache is current.
	pollCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := gs.sendReq(pollCtx, "sessions.usage", map[string]any{"key": sessionKey, "range": "all", "groupBy": "family", "limit": 1})
	if err == nil {
		read, write, err = parseSessionCacheTokens(resp.Payload)
	}
	gs.ctxMu.Lock()
	gs.cacheUsagePollFailed = err != nil
	if err == nil {
		gs.cacheUsagePolledAt = time.Now()
	}
	gs.ctxMu.Unlock()
	if err != nil {
		log.Printf("[session] sessions.usage for cache tokens: %v", err)
		return last.cacheReadTokens, last.cacheWriteTokens
	}
	return read, write
}

// maxIntPtr returns the larger of two optional counters, or whichever is set.
func maxIntPtr(a, b *int) *int {
	if a == nil {
		return b
	}
	if b == nil || *a > *b {
		return a
	}
	return b
}

// parseSessionCacheTokens extracts cacheRead/cacheWrite from the single
// session in a sessions.usage response.
func parseSessionCacheTokens(payload []byte) (read, write *int, err error) {
	var parsed struct {
		Sessions []struct {
			Usage *struct {
				CacheRead  *float64 `json:"cacheRead"`
				CacheWrite *float64 `json:"cacheWrite"`
			} `json:"usage"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return nil, nil, err
	}
	if len(parsed.Sessions) == 0 || parsed.Sessions[0].Usage == nil {
		return nil, nil, fmt.Errorf("no usage for session")
	}
	toInt := func(v *float64) *int {
		if v == nil {
			return nil
		}
		n := int(*v)
		return &n
	}
	u := parsed.Sessions[0].Usage
	return toInt(u.CacheRead), toInt(u.CacheWrite), nil
}

// countActiveSubagents extracts, from a sessions.list response, how many
// spawned subagent sessions currently have a run in flight. Subagent sessions
// are recognised by the ":subagent:" marker in their key — the agent-id half
// of the key varies across OpenClaw versions (there is an upstream issue about
// exactly that), the marker does not. Only an explicit hasActiveRun=true
// counts: a missing field is "no information", and activeRunIds is
// deliberately not consulted at all — it may be absent or empty even while
// hasActiveRun is true, so its absence must never be read as "idle".
//
// A payload without a sessions index at all is an error, not zero: zero is a
// positive "nothing running" claim the hub acts on, and it must never be
// fabricated from a response shape we did not understand.
func countActiveSubagents(payload []byte) (int, error) {
	var parsed struct {
		Sessions *[]struct {
			Key          string `json:"key"`
			HasActiveRun *bool  `json:"hasActiveRun"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return 0, fmt.Errorf("unmarshal sessions.list response: %w", err)
	}
	if parsed.Sessions == nil {
		return 0, fmt.Errorf("sessions.list response carries no sessions index")
	}
	count := 0
	sawAnyKey := false
	for _, row := range *parsed.Sessions {
		if row.Key != "" {
			sawAnyKey = true
		}
		if strings.Contains(row.Key, ":subagent:") && row.HasActiveRun != nil && *row.HasActiveRun {
			count++
		}
	}
	// A non-empty index in which no row carried a key is the row-level version
	// of the shape problem above: the gateway is telling us about sessions in
	// a vocabulary we do not speak (the upstream key-shape drift again), so
	// zero here would be fabricated, not observed.
	if len(*parsed.Sessions) > 0 && !sawAnyKey {
		return 0, fmt.Errorf("sessions.list rows carry no recognisable key")
	}
	return count, nil
}

// subagentHeartbeatFields turns one subagent-activity poll into the optional
// heartbeat fields and a log-line suffix. The contract the hub depends on:
// both fields are present iff the poll actually succeeded — a not-ready
// gateway or any poll error yields nil, so the hub sees "no information"
// rather than a fabricated "nothing running" (which it would treat as
// positive evidence and clear its suppression state). failLogged quiets the
// error log after the first miss, since an older gateway without
// sessions.list would otherwise fail every heartbeat forever; a success
// re-arms it.
func subagentHeartbeatFields(gatewayReady bool, poll func() (int, error), failLogged *bool) (map[string]interface{}, string) {
	if !gatewayReady {
		return nil, ""
	}
	count, err := poll()
	if err != nil {
		if !*failLogged {
			log.Printf("[heartbeat] subagent activity poll failed (quieting until it recovers): %v", err)
			*failLogged = true
		}
		return nil, ""
	}
	*failLogged = false
	fields := map[string]interface{}{
		"subagents_active":      count > 0,
		"subagent_active_count": count,
	}
	return fields, fmt.Sprintf(" subagents_active=%v subagent_active_count=%d", count > 0, count)
}

// pollSubagentActivity polls sessions.list and reports how many spawned
// subagent sessions have a run in flight. Best-effort, same shape as
// refreshContextUsage: bounded per-call context, and the caller logs and moves
// on. The hub uses the result to tell "parked on sessions_yield while spawned
// work runs" apart from a genuine stall, which per-session turn state cannot
// see (subagent activity does not make the parent session busy).
func (gs *gatewaySession) pollSubagentActivity(ctx context.Context) (int, error) {
	pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := gs.sendReq(pollCtx, "sessions.list", map[string]interface{}{})
	if err != nil {
		return 0, err
	}
	return countActiveSubagents(resp.Payload)
}

// ContextUsage returns the last-known context window usage percentage (0-100).
func (gs *gatewaySession) ContextUsage() int {
	gs.ctxMu.RLock()
	defer gs.ctxMu.RUnlock()
	return gs.contextUsage
}

func (gs *gatewaySession) Usage() gatewayUsage {
	gs.ctxMu.RLock()
	defer gs.ctxMu.RUnlock()
	return gs.usage
}

// IsReady returns true once the persistent gateway session is established.
func (gs *gatewaySession) IsReady() bool {
	gs.readyMu.RLock()
	defer gs.readyMu.RUnlock()
	return gs.ready
}

func gatewayProcessExited() bool {
	gatewayProcessState.RLock()
	defer gatewayProcessState.RUnlock()
	return gatewayProcessState.exited
}

func gatewayRestartCount() int {
	gatewayProcessState.RLock()
	defer gatewayProcessState.RUnlock()
	return gatewayProcessState.restartCount
}

func markGatewayProcessRunning() {
	gatewayProcessState.Lock()
	gatewayProcessState.exited = false
	gatewayProcessState.Unlock()
}

func incrementGatewayRestartCount() int {
	gatewayProcessState.Lock()
	defer gatewayProcessState.Unlock()
	gatewayProcessState.restartCount++
	return gatewayProcessState.restartCount
}

func gatewayRestartBaseFromEnv() int {
	count, err := strconv.Atoi(os.Getenv("ELASTICCLAW_BRIDGE_RESTARTS"))
	if err != nil || count < 0 {
		return 0
	}
	return count
}

func markGatewayProcessExited() {
	gatewayProcessState.Lock()
	gatewayProcessState.exited = true
	gs := gatewayProcessState.session
	gatewayProcessState.Unlock()

	// Match readLoop's disconnect path so a caller waiting on a turn gets an
	// immediate error rather than waiting for its deadline.
	if gs == nil {
		return
	}
	gs.infMu.RLock()
	inf := gs.inFlight
	gs.infMu.RUnlock()
	if inf != nil {
		deliverInFlight(inf, agentResult{err: fmt.Errorf("gateway process exited")})
	}
}

func setActiveGatewaySession(gs *gatewaySession) {
	gatewayProcessState.Lock()
	gatewayProcessState.session = gs
	gatewayProcessState.Unlock()
}

func activeGatewaySession() *gatewaySession {
	gatewayProcessState.RLock()
	defer gatewayProcessState.RUnlock()
	return gatewayProcessState.session
}
func injectGatewayNudge(ctx context.Context, text string) {
	gs := activeGatewaySession()
	if gs == nil || !gs.IsReady() {
		log.Printf("[status] dropping nudge: gateway session not ready")
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	sent, err := gs.sendTurnScopedReq(reqCtx, "sessions.send", map[string]string{"key": gs.getSessionKey(), "message": text})
	if !sent {
		log.Printf("[status] dropping nudge: no turn in flight")
		return
	}
	if err != nil {
		log.Printf("[status] nudge injection failed: %v", err)
	}
}

// sendTurnScopedReq dispatches a request only while a turn is in flight,
// holding infMu across the check AND the WebSocket write so the readLoop
// cannot mark the turn finished in between (closing the turnInFlight/send
// TOCTOU). The response is awaited without the lock — the readLoop needs
// infMu.Lock to clear inFlight, so holding it across the await would
// deadlock. Returns sent=false when no turn was in flight at write time.
func (gs *gatewaySession) sendTurnScopedReq(ctx context.Context, method string, params interface{}) (bool, error) {
	paramsJSON, _ := json.Marshal(params)
	reqID := randomID()
	ch := make(chan gwFrame, 1)

	gs.pendMu.Lock()
	gs.pending[reqID] = ch
	gs.pendMu.Unlock()
	cleanup := func() {
		gs.pendMu.Lock()
		delete(gs.pending, reqID)
		gs.pendMu.Unlock()
	}

	gs.infMu.RLock()
	if gs.inFlight == nil {
		gs.infMu.RUnlock()
		cleanup()
		return false, nil
	}
	conn := gs.currentConn()
	// Short write deadline: the RLock stalls readLoop writers (turn-end
	// bookkeeping) until the write returns, so don't hold it for the full
	// request timeout against a wedged socket.
	writeCtx, writeCancel := context.WithTimeout(ctx, 5*time.Second)
	err := wsjson.Write(writeCtx, conn, gwFrame{Type: "req", ID: reqID, Method: method, Params: paramsJSON})
	writeCancel()
	gs.infMu.RUnlock()
	if err != nil {
		cleanup()
		return true, fmt.Errorf("%s write: %w", method, err)
	}

	select {
	case resp := <-ch:
		if !resp.OK {
			msg := "unknown"
			if resp.Error != nil {
				msg = resp.Error.Message
			}
			return true, fmt.Errorf("%s failed: %s", method, msg)
		}
		return true, nil
	case <-ctx.Done():
		cleanup()
		return true, ctx.Err()
	}
}

func (gs *gatewaySession) setReady() {
	gs.readyMu.Lock()
	gs.ready = true
	gs.readyMu.Unlock()
	// Initial context usage refresh now that session is ready
	go gs.refreshContextUsage(context.Background())
}

func (gs *gatewaySession) createFreshSession(ctx context.Context, reason string) error {
	log.Printf("[session] creating fresh session after %s", reason)
	resp, err := gs.sendReq(ctx, "sessions.create", map[string]string{"agentId": "main"})
	if err != nil {
		return fmt.Errorf("sessions.create: %w", err)
	}
	var payload struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(resp.Payload, &payload)
	if payload.Key == "" {
		return fmt.Errorf("sessions.create returned empty key")
	}
	gs.setSessionKey(payload.Key)
	saveBridgeSession(payload.Key)
	gs.reapplyModel(ctx, payload.Key, gs.sendReq)
	if err := gs.subscribe(ctx); err != nil {
		return err
	}
	gs.ctxMu.Lock()
	gs.contextUsage = 0
	gs.ctxMu.Unlock()
	gs.setReady()
	log.Printf("[session] recovered with fresh session: %s", gs.getSessionKey())
	return nil
}

func (gs *gatewaySession) abortSession(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	if _, err := gs.sendReq(ctx, "sessions.abort", map[string]string{"key": key}); err != nil {
		return fmt.Errorf("sessions.abort: %w", err)
	}
	return nil
}

// probeSession verifies that the existing persistent session remains usable
// without sending another turn. It is deliberately read-only: a lifecycle
// failure can happen after OpenClaw accepted the original message, so replaying
// it could duplicate tool side effects.
func (gs *gatewaySession) probeSession(ctx context.Context, key string) error {
	if key == "" {
		return fmt.Errorf("cannot probe session without a session key")
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := gs.sendReq(probeCtx, "sessions.describe", map[string]string{"key": key})
	return err
}

// providerRequestFormatErrorFragment is emitted by OpenClaw when a provider
// rejects the assembled request schema or tool payload. Session recovery
// depends on this upstream compatibility string, so keep the coupling explicit.
const providerRequestFormatErrorFragment = "provider rejected the request schema or tool payload"

// providerRefusalErrorFragment is OpenClaw's user-facing text for an Anthropic
// safety refusal of this category: "The provider refused this request
// (category: reasoning_extraction). Revise the request and try again." The
// refusal is deterministic for the session's transcript: every later turn in
// that session is refused too, including a human "try again". In production
// (Faster, Nov 2026) only a fresh session (/new plus a re-brief) recovered.
const providerRefusalErrorFragment = "provider refused this request (category: reasoning_extraction)"

const (
	sessionRotatedErrorSuffix   = "OpenClaw session reset so the next message can continue"
	sessionPreservedErrorSuffix = "OpenClaw session preserved; the turn was aborted but its history is intact"
)

// sessionPreservedError records the session that a read-only probe verified.
// The key is checked again immediately before notifying the hub because a
// concurrent reconnect may replace the session after SendMessage returns.
type sessionPreservedError struct {
	err    error
	key    string
	reason string
}

type sessionRotatedError struct {
	err         error
	reason      string
	previousKey string
}

func (e *sessionRotatedError) Error() string {
	return fmt.Sprintf("%v; %s", e.err, sessionRotatedErrorSuffix)
}
func (e *sessionRotatedError) Unwrap() error { return e.err }

func (e *sessionPreservedError) Error() string {
	return fmt.Sprintf("%v; %s", e.err, sessionPreservedErrorSuffix)
}

func (e *sessionPreservedError) Unwrap() error { return e.err }

func isRecoverableSessionSendError(err error) bool {
	var sendErr *sessionSendRequestError
	if !errors.As(err, &sendErr) {
		return false
	}
	// Note: session file lock conflicts are deliberately absent here — they
	// are handled earlier in SendMessage with same-session retries.
	msg := strings.ToLower(sendErr.err.Error())
	return strings.Contains(msg, "context overflow") ||
		strings.Contains(msg, "prompt too large") ||
		isProviderRequestFormatError(sendErr.err)
}

func isProviderRequestFormatError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, providerRequestFormatErrorFragment)
}

func isProviderRefusalError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), providerRefusalErrorFragment)
}

// isRecoverableSessionLifecycleError identifies failures that can leave an
// accepted OpenClaw turn stuck in the persistent session. Unlike a rejected
// sessions.send request, these turns must not be replayed because they may
// already have performed tool side effects. Timeouts and lock conflicts probe
// and re-attach intact history; provider-rejected or provider-refused
// transcripts must be replaced. A refusal is recovered the same way even when
// sessions.send itself reports it: the poisoned transcript refuses every
// retry, and rotating through the session_rotated edge re-briefs the fresh
// session with task context instead of replaying a bare message into it.
func isRecoverableSessionLifecycleError(err error) bool {
	if err == nil {
		return false
	}
	if isProviderRefusalError(err) {
		return true
	}
	var sendErr *sessionSendRequestError
	if errors.As(err, &sendErr) {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || isProviderRequestFormatError(err) || isSessionFileLockConflictError(err)
}

// sessionRotationReason names why a recoverable lifecycle error replaced the
// session. A refusal wins over every other cause: only the provider_refusal
// re-brief omits the earlier agent output that would poison the new session.
func sessionRotationReason(err error) string {
	switch {
	case isProviderRefusalError(err):
		return types.SessionLossReasonProviderRefusal
	case isSessionFileLockConflictError(err):
		return types.SessionLossReasonLockConflict
	case errors.Is(err, context.DeadlineExceeded):
		return types.SessionLossReasonTurnTimeout
	case isProviderRequestFormatError(err):
		return types.SessionLossReasonProviderError
	default:
		return types.SessionLossReasonUnknown
	}
}

// isSessionFileLockConflictError detects OpenClaw 2026.7.x's "session file
// changed while embedded prompt lock was released" error. That error indicates
// the on-disk session transcript was modified unexpectedly. A read-only probe
// determines whether the persistent session survived before recovery discards
// it. OpenClaw 2026.9.x removed this error class (sends queue behind active
// work instead), so this matcher is inert there — kept for the pinned-fallback
// path and older state dirs.
func isSessionFileLockConflictError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "session file changed") && strings.Contains(msg, "embedded prompt lock")
}

// isSessionAdmissionConflictError detects OpenClaw 2026.9.x's retryable
// session-admission rejections from chat.send: the request was never accepted
// (no tool side effects), so replaying the same message on the same session is
// safe. The gateway's typed responders put PROSE in the wire error message and
// the hyphenated reason only in error.details.reason ("goal-session-busy" →
// "This session still has active or queued work. Wait for it to finish, then
// retry the Goal.", session-routing-changed → "session routing changed; review
// and retry", active-leaf-changed → "active branch changed; review and retry",
// session-settings-changed → "Session settings changed before send. Retry."),
// and this bridge surfaces only the message, so the prose forms are the ones
// that hit production. The reason-code forms are matched too: admission
// errors that bypass the typed responders surface via formatForLog with the
// bare internal message, which is the reason code itself.
// Do NOT match "session file changed since it was read" (session_file_conflict
// file-edit error) here — it is unrelated to send admission.
func isSessionAdmissionConflictError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "goal-session-busy"),
		strings.Contains(msg, "active or queued work"):
		return true
	case strings.Contains(msg, "changed while starting work"):
		return true
	case strings.Contains(msg, "session routing changed"),
		strings.Contains(msg, "session-routing-changed"):
		return true
	case strings.Contains(msg, "active branch changed"),
		strings.Contains(msg, "active-leaf-changed"):
		return true
	case strings.Contains(msg, "session settings changed before send"),
		strings.Contains(msg, "session-settings-changed"):
		return true
	}
	return false
}

// isSessionSendRetryableConflict reports whether a sessions.send request
// rejection can be retried on the same session without side effects.
func isSessionSendRetryableConflict(err error) bool {
	return isSessionFileLockConflictError(err) || isSessionAdmissionConflictError(err)
}

// sessionLockConflictRetryDelays backs off between same-session retries when
// sessions.send is rejected without the turn being accepted (no tool side
// effects): the 2026.7.x embedded-prompt-lock conflict, and 2026.9.x
// retryable session-admission rejections (goal-session-busy, session changed
// while starting work, routing/leaf/settings changes). Retrying preserves the
// transcript that a session rotation would discard. A variable so tests can
// shorten it.
var sessionLockConflictRetryDelays = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}

// sessionMismatchCheckHook is a test seam invoked right before SendMessage
// checks the turn key against the current session key in its lock-conflict
// recovery path. Tests can override it to land a concurrent rotation exactly
// inside that otherwise-unhittable-by-timing window. A no-op in production.
var sessionMismatchCheckHook = func() {}

// beforeSessionSendHook is a test seam invoked after sendMessageOnce registers
// the in-flight turn and before it writes sessions.send, so tests can land a
// gateway reconnect inside that window. A no-op in production.
var beforeSessionSendHook = func() {}

// isSessionRotatedError reports whether SendMessage recovered from a session
// lock conflict by rotating to a fresh session. In that case the original turn
// cannot be completed, but the next hub message can continue. The bridge should
// not deliver the error text as a normal claw response (which would confuse the
// workflow pipeline), but it should still close the turn so the hub drains the
// next queued message.
func isSessionRotatedError(err error) bool {
	return err != nil && strings.Contains(err.Error(), sessionRotatedErrorSuffix) && !strings.Contains(err.Error(), sessionPreservedErrorSuffix)
}

// isSessionPreservedError reports a read-only probe confirmed that a mid-turn
// lock conflict did not discard the persistent transcript.
func isSessionPreservedError(err error) bool {
	return err != nil && strings.Contains(err.Error(), sessionPreservedErrorSuffix) && !strings.Contains(err.Error(), sessionRotatedErrorSuffix)
}

func preservedSessionKey(err error) (string, bool) {
	var preserved *sessionPreservedError
	if errors.As(err, &preserved) {
		return preserved.key, true
	}
	return "", false
}

func sessionLossReason(err error) string {
	var preserved *sessionPreservedError
	if errors.As(err, &preserved) && preserved.reason != "" {
		return preserved.reason
	}
	var rotated *sessionRotatedError
	if errors.As(err, &rotated) && rotated.reason != "" {
		return rotated.reason
	}
	return types.SessionLossReasonUnknown
}

func previousSessionKey(err error) string {
	var rotated *sessionRotatedError
	if errors.As(err, &rotated) {
		return rotated.previousKey
	}
	return ""
}

// sessionRecoveryOutcome decides which hub edge a finished turn's error maps
// to. currentKey is read at emit time: a readLoop reconnect can rotate the
// session after SendMessage decided the session survived, and announcing
// "history intact" into a fresh empty session would tell the agent to
// continue work it cannot see.
func sessionRecoveryOutcome(agentErr error, currentKey string) string {
	if preservedKey, ok := preservedSessionKey(agentErr); ok {
		if preservedKey == currentKey {
			return "preserved"
		}
		return "rotated"
	}
	if isSessionRotatedError(agentErr) {
		return "rotated"
	}
	return ""
}

func buildSessionRecoveryEdge(gs *gatewaySession, agentErr error, outcome string) types.SessionRecoveryEdge {
	edge := types.SessionRecoveryEdge{Reason: sessionLossReason(agentErr)}
	gs.sessionMu.RLock()
	if outcome == "preserved" {
		edge.PreviousSessionKey = gs.sessionKey
	} else {
		edge.SessionKey = gs.sessionKey
		edge.PreviousSessionKey = previousSessionKey(agentErr)
		if edge.PreviousSessionKey == "" {
			edge.PreviousSessionKey, _ = preservedSessionKey(agentErr)
		}
		edge.Digest = gs.previousDigest
		edge.TranscriptPath = gs.previousTranscriptPath
	}
	gs.sessionMu.RUnlock()
	if outcome == "preserved" {
		edge.TranscriptPath = resolveSessionTranscriptPath(edge.PreviousSessionKey)
	}
	return edge
}

func reportSessionRecovery(agentErr error, messageID string, reply *string, gwSession *gatewaySession, writeActivity func(agentActivity), writeHub func(hubMsg) error, queue *msgQueue) bool {
	currentKey := gwSession.getSessionKey()
	outcome := sessionRecoveryOutcome(agentErr, currentKey)
	if outcome == "preserved" {
		reason := sessionLossReason(agentErr)
		message := fmt.Sprintf("OpenClaw session preserved after lock conflict; continuing from intact history (%v)", agentErr)
		if reason == types.SessionLossReasonTurnTimeout {
			message = fmt.Sprintf("OpenClaw session preserved after turn timeout; continuing from intact history (%v)", agentErr)
		}
		writeActivity(agentActivity{Kind: "session_preserved", Message: message})
		*reply = ""
		// This check and notification cannot be atomic without holding the session
		// lock across a network write. A reconnect can still replace the session in
		// this tiny gap; that is acceptable because continuation prompts require git
		// status before repeating work, while locking during I/O would be riskier.
		recovery := buildSessionRecoveryEdge(gwSession, agentErr, outcome)
		recovery.InterruptedMessageID = messageID
		payload, _ := json.Marshal(recovery)
		edge := hubMsg{Type: "session_preserved", Payload: payload}
		if err := writeHub(edge); err != nil {
			log.Printf("[bridge] recovery edge write failed, queuing for replay: %v", err)
			queue.pushControl(edge)
		}
	} else if outcome == "rotated" {
		reason := sessionLossReason(agentErr)
		activityMessage := fmt.Sprintf("OpenClaw session rotated; waiting for next message (reason=%s, %v)", reason, agentErr)
		if preservedKey, ok := preservedSessionKey(agentErr); ok && preservedKey != currentKey {
			activityMessage = fmt.Sprintf("OpenClaw session was replaced by a concurrent reconnect; waiting for next message (reason=%s, %v)", reason, agentErr)
		}
		writeActivity(agentActivity{Kind: "session_rotated", Message: activityMessage})
		*reply = ""
		recovery := buildSessionRecoveryEdge(gwSession, agentErr, outcome)
		recovery.InterruptedMessageID = messageID
		keyPayload, _ := json.Marshal(recovery)
		edge := hubMsg{Type: "session_rotated", Payload: keyPayload}
		if err := writeHub(edge); err != nil {
			log.Printf("[bridge] recovery edge write failed, queuing for replay: %v", err)
			queue.pushControl(edge)
		}
	}
	return outcome != ""
}

func sessionLockConflictProbeBudget() time.Duration {
	var budget time.Duration
	for range sessionLockConflictRetryDelays {
		budget += 5 * time.Second
	}
	for _, delay := range sessionLockConflictRetryDelays {
		budget += delay
	}
	return budget + 5*time.Second
}

// SendMessage sends a user message to the persistent session, streams chunks
// via onChunk, and returns the full response text. The first turn after a
// stage model was patched is probed: a model error on it resets the session to
// the default model and re-runs the same message once.
func (gs *gatewaySession) SendMessage(ctx context.Context, message, messageID string, onChunk func(string), onActivity func(agentActivity)) (string, error) {
	// Serialise: only one message in flight at a time, across both attempts.
	gs.sendMu.Lock()
	defer gs.sendMu.Unlock()
	defer gs.branches.trigger()
	probe := gs.takeProbeAtTurnStart()
	if probe == nil {
		return gs.sendMessageLocked(ctx, message, messageID, onChunk, onActivity)
	}
	out := &turnEmissions{}
	reply, err := gs.sendMessageLocked(ctx, message, messageID, out.wrapChunk(onChunk), out.wrapActivity(onActivity))
	if err == nil {
		gs.clearProbe(probe)
		return reply, err
	}
	class, ok := types.ClassifySessionModelError(err.Error())
	if !ok || isSessionRecoveryError(err) {
		// Limits, 429/5xx, timeouts, transport and session recovery are never
		// fallback triggers.
		gs.clearProbe(probe)
		return reply, err
	}
	if !gs.fallBackToDefault(probe, class, err) {
		return reply, err
	}
	if out.any.Load() {
		// The failed attempt already streamed output or ran tools: never replay.
		return reply, err
	}
	log.Printf("[session-model] re-running turn on the default model after %s", class)
	return gs.sendMessageLocked(ctx, message, messageID, onChunk, onActivity)
}

// turnEmissions records whether a turn produced visible output or tool side
// effects, which forbids replaying it.
type turnEmissions struct {
	any atomic.Bool
}

func (e *turnEmissions) wrapChunk(onChunk func(string)) func(string) {
	return func(chunk string) {
		e.any.Store(true)
		if onChunk != nil {
			onChunk(chunk)
		}
	}
}

func (e *turnEmissions) wrapActivity(onActivity func(agentActivity)) func(agentActivity) {
	return func(activity agentActivity) {
		if activity.Kind == "tool" {
			e.any.Store(true)
		}
		if onActivity != nil {
			onActivity(activity)
		}
	}
}

func isSessionRecoveryError(err error) bool {
	var rotated *sessionRotatedError
	var preserved *sessionPreservedError
	return errors.As(err, &rotated) || errors.As(err, &preserved)
}

// takeProbeAtTurnStart returns the probe armed before this turn started, if
// any. The probe stays armed until clearProbe or a fallback consumes it; a
// probe is never mutated after arming, so sharing the pointer is safe.
func (gs *gatewaySession) takeProbeAtTurnStart() *modelProbe {
	gs.modelMu.Lock()
	defer gs.modelMu.Unlock()
	return gs.probe
}

// clearProbe disarms probe unless a newer arm replaced it meanwhile.
func (gs *gatewaySession) clearProbe(probe *modelProbe) {
	gs.modelMu.Lock()
	defer gs.modelMu.Unlock()
	if gs.probe != nil && gs.probe.armedSeq == probe.armedSeq {
		gs.probe = nil
	}
}

// turnFallbackPatchTimeout bounds the model:null patch after a probed turn failed.
const turnFallbackPatchTimeout = 10 * time.Second

// fallBackToDefault resets the session to the default model after the probed
// turn failed with a model error and reports it. It reports false when the
// turn must not be retried: a newer session_model landed (its intent is kept
// and nothing is reported) or the reset patch failed. Caller holds sendMu and
// neither reconnectMu nor modelMu (order sendMu → reconnectMu → modelMu).
func (gs *gatewaySession) fallBackToDefault(probe *modelProbe, class string, turnErr error) bool {
	errText := truncateRunes(turnErr.Error(), sessionModelErrorMaxRunes)
	// A reconnect re-applies the stage model on its new connection before
	// installing it; resetting the dropped connection meanwhile would fail and
	// leave the new session on the stage model. Wait for the install instead.
	gs.reconnectMu.Lock()
	defer gs.reconnectMu.Unlock()
	gs.modelMu.Lock()
	if gs.desiredGen != probe.gen {
		gs.modelMu.Unlock()
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), turnFallbackPatchTimeout)
	resp, err := gs.sendReq(ctx, "sessions.patch", sessionModelPatchParams(gs.getSessionKey(), ""))
	cancel()
	if err != nil {
		if gs.probe != nil && gs.probe.armedSeq == probe.armedSeq {
			gs.probe = nil
		}
		gs.modelMu.Unlock()
		log.Printf("[session-model] reset after %s on generation %d failed: %v", class, probe.gen, err)
		gs.reportModelAck(types.SessionModelAck{
			Source:     types.SessionModelSourceTurn,
			Generation: probe.gen,
			Transient:  isGatewayTransportError(resp, err),
			ErrorClass: class,
			Model:      probe.model,
			Error:      errText,
		})
		return false
	}
	gs.desiredModel, gs.desiredGen = "", probe.gen
	gs.appliedModel, gs.appliedGen = "", probe.gen
	gs.fellBackGen, gs.fellBackClass = probe.gen, class
	gs.probe = nil
	gs.persistModelLocked()
	gs.modelMu.Unlock()
	log.Printf("[session-model] %s on generation %d; fell back to the default model", class, probe.gen)
	gs.reportModelAck(types.SessionModelAck{
		Source:     types.SessionModelSourceTurn,
		Generation: probe.gen,
		OK:         true,
		Status:     types.SessionModelStatusFellBack,
		FellBack:   true,
		ErrorClass: class,
		Model:      probe.model,
		Error:      errText,
	})
	return true
}

// sendMessageLocked runs one turn with today's send, retry and session
// recovery rules. Caller holds sendMu.
func (gs *gatewaySession) sendMessageLocked(ctx context.Context, message, messageID string, onChunk func(string), onActivity func(agentActivity)) (string, error) {
	gs.infMu.Lock()
	gs.turnMessageID = messageID
	gs.infMu.Unlock()
	defer func() {
		gs.infMu.Lock()
		gs.turnMessageID = ""
		gs.infMu.Unlock()
	}()

	delays := []time.Duration{2 * time.Second, 5 * time.Second}
	gatewayRetried := false
	lockConflictRetries := 0
	for attempt := 0; ; attempt++ {
		conn := gs.currentConn()
		// Anchor the session to the turn when it is sent. readLoop can replace
		// the session without sendMu; announcing intact history for a different
		// session would tell the agent to continue work it cannot see.
		turnKey := gs.getSessionKey()
		reply, err := gs.sendMessageOnce(ctx, turnKey, message, onChunk, onActivity)
		// Retry only failures from the initial sessions.send request. Once the
		// request is accepted, chunks may already be visible to the UI, so stream
		// or lifecycle errors must not replay the turn.
		if err == nil {
			return reply, err
		}
		if isRetryableLLMSendRequestError(err) && attempt < len(delays) {
			delay := delays[attempt]
			log.Printf("[gateway] transient LLM error on attempt %d/%d: %v — retrying in %s", attempt+1, len(delays)+1, err, delay)
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return "", ctx.Err()
			}
			continue
		}
		if !gatewayRetried && isRetryableGatewaySendRequestError(err) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			reconnectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			reconnected, replacedSession, previousKey, reconnectErr := gs.reconnectGateway(reconnectCtx, conn)
			cancel()
			if reconnectErr != nil {
				return "", fmt.Errorf("%w; gateway reconnect failed: %v", err, reconnectErr)
			}
			if reconnected {
				if replacedSession {
					gs.notifySessionReplaced(previousKey, messageID)
				}
				gatewayRetried = true
				log.Printf("[gateway] retrying message after reconnecting closed gateway connection")
			} else {
				log.Printf("[gateway] retrying message after another goroutine reconnected gateway")
			}
			continue
		}
		// A lock conflict rejected at the sessions.send request means the turn
		// was never accepted, so replaying the same message on the same session
		// is safe. The previous turn is likely still flushing its session file;
		// back off and retry before considering rotation, which would discard
		// the transcript. Mid-turn lifecycle lock conflicts are handled below
		// with read-only probes only: those turns may already have side effects
		// and must not be retried.
		var sendReqErr *sessionSendRequestError
		if errors.As(err, &sendReqErr) && isSessionSendRetryableConflict(err) && lockConflictRetries < len(sessionLockConflictRetryDelays) {
			delay := sessionLockConflictRetryDelays[lockConflictRetries]
			lockConflictRetries++
			log.Printf("[gateway] session send admission conflict (attempt %d/%d) — retrying same session in %s: %v", lockConflictRetries, len(sessionLockConflictRetryDelays), delay, err)
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return "", ctx.Err()
			}
			continue
		}
		if isRecoverableSessionLifecycleError(err) {
			// Test seam: lets tests land a concurrent rotation exactly between
			// the turn's lifecycle error and this mismatch check, which is
			// otherwise a window too narrow to hit reliably by timing alone.
			// No-op in production.
			sessionMismatchCheckHook()
			if isSessionFileLockConflictError(err) && gs.getSessionKey() != turnKey {
				return reply, &sessionRotatedError{err: err, reason: types.SessionLossReasonLockConflict, previousKey: turnKey}
			}
			abortCtx, abortCancel := context.WithTimeout(context.Background(), 5*time.Second)
			abortErr := gs.abortSession(abortCtx, turnKey)
			abortCancel()
			if abortErr != nil {
				log.Printf("[session] failed to abort poisoned session before recovery: %v", abortErr)
			}
			// A refused transcript is never worth preserving, even when the
			// error also carries a deadline or lock conflict.
			if !isProviderRefusalError(err) && (isSessionFileLockConflictError(err) || (errors.Is(err, context.DeadlineExceeded) && abortErr == nil)) {
				origKey := turnKey
				reason := types.SessionLossReasonLockConflict
				if errors.Is(err, context.DeadlineExceeded) {
					reason = types.SessionLossReasonTurnTimeout
				}
				// Recovery must finish even when the accepted turn's deadline has
				// elapsed: it only performs read-only probes, then establishes a
				// continuation edge without replaying that turn.
				probeCtx, probeCancel := context.WithTimeout(context.Background(), sessionLockConflictProbeBudget())
				for probeAttempt, delay := range sessionLockConflictRetryDelays {
					log.Printf("[gateway] mid-turn session file lock conflict; probing same session after %s (attempt %d/%d): %v", delay, probeAttempt+1, len(sessionLockConflictRetryDelays), err)
					select {
					case <-time.After(delay):
					case <-probeCtx.Done():
						break
					}
					if probeCtx.Err() != nil {
						break
					}
					if gs.getSessionKey() != origKey {
						probeCancel()
						return reply, &sessionRotatedError{err: err, reason: reason, previousKey: origKey}
					}
					if probeErr := gs.probeSession(probeCtx, origKey); probeErr == nil {
						if gs.getSessionKey() != origKey {
							probeCancel()
							return reply, &sessionRotatedError{err: err, reason: reason, previousKey: origKey}
						}
						probeCancel()
						log.Printf("[session] preserved session after %s", reason)
						return reply, &sessionPreservedError{err: err, key: origKey, reason: reason}
					} else {
						log.Printf("[session] probe after %s failed: %v", reason, probeErr)
					}
				}
				probeCancel()
			}
			recoveryCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			resetErr := gs.createFreshSession(recoveryCtx, err.Error())
			cancel()
			if resetErr != nil {
				return reply, fmt.Errorf("%w; session recovery failed: %v", err, resetErr)
			}
			return reply, &sessionRotatedError{err: err, reason: sessionRotationReason(err), previousKey: turnKey}
		}
		// Same-session retries exhausted: rotate as a last resort and surface
		// the reset error instead of silently replaying, so the hub injects a
		// resume prompt with task context into the fresh session.
		if errors.As(err, &sendReqErr) && isSessionSendRetryableConflict(err) {
			abortCtx, abortCancel := context.WithTimeout(context.Background(), 5*time.Second)
			abortErr := gs.abortSession(abortCtx, turnKey)
			abortCancel()
			if abortErr != nil {
				log.Printf("[session] failed to abort session before recovery after exhausted retries: %v", abortErr)
			}
			recoveryCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			resetErr := gs.createFreshSession(recoveryCtx, err.Error())
			cancel()
			if resetErr != nil {
				return "", fmt.Errorf("%w; session recovery failed: %v", err, resetErr)
			}
			return "", &sessionRotatedError{err: err, reason: types.SessionLossReasonLockConflict, previousKey: turnKey}
		}
		if !isRecoverableSessionSendError(err) {
			return reply, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}

		recoveryCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		resetErr := gs.createFreshSession(recoveryCtx, err.Error())
		cancel()
		if resetErr != nil {
			return "", fmt.Errorf("%w; session recovery failed: %v", err, resetErr)
		}

		log.Printf("[session] retrying message in fresh session after recoverable error")
		return gs.sendMessageOnce(ctx, gs.getSessionKey(), message, onChunk, onActivity)
	}
}

func (gs *gatewaySession) sendMessageOnce(ctx context.Context, turnKey, message string, onChunk func(string), onActivity func(agentActivity)) (string, error) {
	// Bind the turn to one connection: a disconnect of an older connection
	// must not fail a turn that a newer one went on to accept.
	conn := gs.currentConn()
	inf := &inFlightState{
		conn:         conn,
		onChunk:      onChunk,
		onActivity:   onActivity,
		slashCommand: strings.HasPrefix(strings.TrimSpace(message), "/"),
		done:         make(chan agentResult, 1),
	}
	gs.infMu.Lock()
	gs.inFlight = inf
	gs.infMu.Unlock()
	defer func() {
		gs.infMu.Lock()
		gs.inFlight = nil
		gs.infMu.Unlock()
	}()

	beforeSessionSendHook()

	// Send the message
	_, err := gs.sendReqVia(ctx, conn, "sessions.send", map[string]string{
		"key":     turnKey,
		"message": message,
	})
	if err != nil {
		return "", &sessionSendRequestError{err: err}
	}
	log.Printf("[gateway] message sent, streaming response...")
	inf.mu.Lock()
	inf.modelWaitStartedAt = time.Now()
	inf.lastModelPulseAt = time.Time{}
	inf.mu.Unlock()
	inf.emitActivity(agentActivity{Kind: "model_started", Message: "Waiting on model response"})

	// Wait for lifecycle/end from the read loop
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case result := <-inf.done:
			if result.err != nil {
				return "", result.err
			}
			if result.undeliverable != "" && deliverableTurnRequired(ctx) {
				return "", errors.New(result.undeliverable)
			}
			// Refresh context usage after each turn (best-effort)
			go gs.refreshContextUsage(context.Background())
			return result.text, nil
		case <-ticker.C:
			if pulse, ok := inf.toolProgressPulse(); ok {
				inf.emitActivity(cleanAgentActivity(pulse))
			} else if pulse, ok := inf.modelProgressPulse(); ok {
				inf.emitActivity(cleanAgentActivity(pulse))
			}
		case <-ctx.Done():
			inf.transcriptOnce.Do(func() { gs.transcript.noteAssistant(inf.assistantText()) })
			return "", ctx.Err()
		}
	}
}

type sessionSendRequestError struct {
	err error
}

func (e *sessionSendRequestError) Error() string {
	return fmt.Sprintf("sessions.send: %v", e.err)
}

func (e *sessionSendRequestError) Unwrap() error {
	return e.err
}

func isRetryableLLMSendRequestError(err error) bool {
	var sendErr *sessionSendRequestError
	if !errors.As(err, &sendErr) {
		return false
	}
	return isRetryableLLMSendError(sendErr.err)
}

func isRetryableGatewaySendRequestError(err error) bool {
	var sendErr *sessionSendRequestError
	if !errors.As(err, &sendErr) {
		return false
	}
	return isRetryableGatewaySendWriteError(sendErr.err)
}

func isRetryableGatewaySendWriteError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.HasPrefix(msg, "sessions.send write:") {
		return false
	}
	if strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "context deadline") ||
		strings.Contains(msg, "deadline exceeded") {
		return false
	}
	return strings.Contains(msg, "use of closed network connection") ||
		strings.Contains(msg, "closed network connection") ||
		strings.Contains(msg, "connection reset by peer") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "unexpected eof") ||
		(strings.Contains(msg, "websocket") && strings.Contains(msg, "closed"))
}

func isMissingGatewaySessionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "session not found") ||
		strings.Contains(msg, "session key not found") ||
		strings.Contains(msg, "unknown session")
}

func isRetryableLLMSendError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "api_error") ||
		strings.Contains(msg, "upstream error") ||
		strings.Contains(msg, "overloaded") ||
		strings.Contains(msg, "temporarily unavailable") ||
		strings.Contains(msg, "rate limit") ||
		strings.Contains(msg, "request timeout") ||
		strings.Contains(msg, "model timeout")
}

func formatActivityDuration(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

// ─── bootstrap mode ─────────────────────────────────────────────────────────
//
// runBootstrap performs all VM setup steps that previously lived in the bash
// heredoc. After runBootstrap returns, main() continues into the normal bridge
// connect loop — no restart required.

// runShell runs a bash -c script, streaming output to log.
func runShell(script string) error {
	cmd := exec.Command("bash", "-c", script)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// nixInstallBg starts the Nix installer in background and returns a done channel.
// The channel receives an error (or nil) when the install finishes.
// Capacity 2 so both setupFlakeEnvironmentSync and finishNix can receive.
func nixInstallBg() <-chan error {
	ch := make(chan error, 2)
	go func() {
		log.Printf("[bootstrap] starting Nix (Determinate Systems) in background...")
		script := `
NIX_INIT_MODE="none"
if command -v systemctl &>/dev/null && systemctl is-system-running --quiet 2>/dev/null; then
  NIX_INIT_MODE="systemd"
fi
` + cliversion.NixInstallerScript
		err := runShell(script)
		if err != nil {
			log.Printf("[bootstrap] Nix install failed: %v", err)
		} else {
			log.Printf("[bootstrap] Nix install complete")
			// Start the daemon immediately in the bg goroutine so that when
			// receivers (setupFlake or finishNix) get the nixDone signal, the
			// daemon is already running. This guarantees devShell pre-eval
			// has the daemon ready.
			// Redirect stdout/stderr *before* & so the daemon does not inherit
			// the pipes from runShell (which waits for pipes to close).
			_ = runShell("sudo /nix/var/nix/profiles/default/bin/nix-daemon >/dev/null 2>&1 &")
			time.Sleep(1 * time.Second)
		}
		ch <- err
		ch <- err // Send twice so both receivers can read
	}()
	return ch
}

// dockerInstallBg starts the Docker Engine installer in background and returns
// a done channel. The channel receives an error (or nil) when the install finishes.
func dockerInstallBg() <-chan error {
	ch := make(chan error, 1)
	go func() {
		log.Printf("[bootstrap] starting Docker install in background...")
		script := `
set -euo pipefail
# Detect OS family (debian vs ubuntu) for the correct Docker repo
. /etc/os-release
if [ "$ID" = "debian" ] && [ -n "$VERSION_CODENAME" ]; then
  DOCKER_REPO="deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/debian $VERSION_CODENAME stable"
  DOCKER_GPG="https://download.docker.com/linux/debian/gpg"
else
  DOCKER_REPO="deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu $VERSION_CODENAME stable"
  DOCKER_GPG="https://download.docker.com/linux/ubuntu/gpg"
fi
# Add Docker's official GPG key
sudo apt-get update -qq
sudo apt-get install -y --fix-broken ca-certificates curl gnupg
sudo install -m 0755 -d /etc/apt/keyrings
` + cliversion.VerifiedAPTKeyScript("$DOCKER_GPG", "/etc/apt/keyrings/docker.gpg", cliversion.DockerKeyFingerprint, "sudo ") + `
sudo chmod a+r /etc/apt/keyrings/docker.gpg
# Add the repository to Apt sources
echo "$DOCKER_REPO" | sudo tee /etc/apt/sources.list.d/docker.list > /dev/null
sudo apt-get update -qq
sudo apt-get install -y --fix-broken docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
echo "Docker: $(docker --version)"
`
		err := runShell(script)
		if err != nil {
			log.Printf("[bootstrap] Docker install failed: %v", err)
		} else {
			log.Printf("[bootstrap] Docker install complete")
		}
		ch <- err
	}()
	return ch
}

// finishDocker waits for the background Docker install to complete and adds
// the current user to the docker group so docker commands work without sudo.
func finishDocker(dockerDone <-chan error) {
	if dockerDone == nil {
		return
	}
	log.Printf("[bootstrap] waiting for Docker install...")
	if err := <-dockerDone; err != nil {
		log.Printf("[bootstrap] Docker install error: %v", err)
		return
	}
	// Add daytona user to docker group (common username on Replicated VMs)
	_ = runShell("sudo usermod -aG docker daytona 2>/dev/null || true")
	_ = runShell("sudo usermod -aG docker root 2>/dev/null || true")
	log.Printf("[bootstrap] Docker ready")
}

// setupFlakeEnvironmentSync is the synchronous version that waits for Nix and sets up the flake.
// Used when we need the flake ready before starting the gateway.
func setupFlakeEnvironmentSync(nixDone <-chan error) error {
	home, _ := os.UserHomeDir()
	workspaceDir := filepath.Join(home, "workspace")
	flakeNixPath := filepath.Join(workspaceDir, "flake.nix")

	if _, err := os.Stat(flakeNixPath); os.IsNotExist(err) {
		return nil
	}

	log.Printf("[bootstrap] flake.nix found in workspace, setting up flake environment (sync)...")

	// Wait for Nix to complete - we need it for the gateway
	if nixDone != nil {
		log.Printf("[bootstrap] waiting for Nix install to complete...")
		select {
		case err := <-nixDone:
			if err != nil {
				return fmt.Errorf("Nix install failed: %w", err)
			}
			log.Printf("[bootstrap] Nix install complete")
		case <-time.After(5 * time.Minute):
			return fmt.Errorf("timeout waiting for Nix install")
		}
	}

	// Ensure nix command is available
	if err := runShell("command -v nix"); err != nil {
		return fmt.Errorf("nix command not available after install: %w", err)
	}

	// Daemon was started by the nixInstallBg goroutine as soon as install completed.
	// Just set env + source + wait for nix to be usable before pre-eval.
	os.Setenv("NIX_REMOTE", "daemon")
	_ = runShell(". /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh 2>/dev/null || true")

	// Probe the *daemon* (not just the client). `nix --version` can succeed
	// with NIX_REMOTE=daemon even if the daemon is not listening.
	// Use `nix store ping` which actually contacts the store/daemon.
	// Fail closed if it never becomes ready (per workspace flake contract).
	for i := 0; i < 30; i++ {
		if err := runShell("nix store ping >/dev/null 2>&1"); err == nil {
			log.Printf("[bootstrap] nix daemon responded to ping after %ds", i)
			break
		}
		if i == 29 {
			return fmt.Errorf("nix daemon did not become ready (nix store ping never succeeded; check /tmp/nix-install.log and daemon logs)")
		}
		time.Sleep(1 * time.Second)
	}

	// Also check for flake.lock
	flakeLockPath := filepath.Join(workspaceDir, "flake.lock")
	hasFlakeLock := false
	if _, err := os.Stat(flakeLockPath); err == nil {
		hasFlakeLock = true
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to stat flake.lock: %w", err)
	}

	flakeFlags := workspaceFlakeFlags(hasFlakeLock)

	// Create a dedicated flake directory
	flakeDir := filepath.Join(home, ".elasticclaw", "flake")
	if err := os.MkdirAll(flakeDir, 0755); err != nil {
		return fmt.Errorf("failed to create flake directory: %w", err)
	}

	// Copy flake.nix and flake.lock to the flake directory
	flakeNixData, err := os.ReadFile(flakeNixPath)
	if err != nil {
		return fmt.Errorf("failed to read flake.nix: %w", err)
	}
	if err := os.WriteFile(filepath.Join(flakeDir, "flake.nix"), flakeNixData, 0644); err != nil {
		return fmt.Errorf("failed to write flake.nix: %w", err)
	}

	if hasFlakeLock {
		flakeLockData, err := os.ReadFile(flakeLockPath)
		if err != nil {
			return fmt.Errorf("failed to read flake.lock: %w", err)
		}
		if err := os.WriteFile(filepath.Join(flakeDir, "flake.lock"), flakeLockData, 0644); err != nil {
			return fmt.Errorf("failed to write flake.lock: %w", err)
		}
	} else if err := os.Remove(filepath.Join(flakeDir, "flake.lock")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove stale flake.lock: %w", err)
	}

	// Create the provider-neutral flake-run wrapper that enters devShells.default.
	// Workspace flakes supply claw-wide tools (e.g. depot). This is the
	// contract used by both the agent gateway and deterministic run steps.
	// We deliberately do not use "nix profile install ." (wrong for dev-shell-only flakes).
	// After nix develop builds the flake's PATH, we append common host binary dirs
	// so bootstrap-installed tools (e.g. gh) and host tools (e.g. Homebrew) are
	// available as fallbacks, while flake packages remain preferred.
	wrapperScript := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
export PATH="/nix/var/nix/profiles/default/bin:$PATH"
. /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh 2>/dev/null || true
cd %q
exec nix develop %s -c bash -c 'export PATH="$PATH:/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin"; exec "$@"' bash "$@"
`, flakeDir, flakeFlags)
	wrapperPath := filepath.Join(home, ".elasticclaw", "flake-run")
	if err := os.WriteFile(wrapperPath, []byte(wrapperScript), 0755); err != nil {
		return fmt.Errorf("failed to write flake wrapper: %w", err)
	}

	// Pre-evaluate the devShell with an inexpensive command. This builds the
	// environment from the pinned flake.lock and fails fast on bad flakes.
	log.Printf("[bootstrap] pre-evaluating workspace devShell via flake-run...")
	if err := runShell(`~/.elasticclaw/flake-run true`); err != nil {
		return fmt.Errorf("workspace flake devShell evaluation failed (try 'nix develop' locally to debug): %w", err)
	}

	log.Printf("[bootstrap] flake environment ready at %s (devShell pre-evaluated)", flakeDir)
	return nil
}

// workspaceFlakeFlags keeps locked inputs as recorded without rewriting
// flake.lock. A lock that is stale against flake.nix still evaluates (Nix
// resolves the missing inputs in memory and warns) instead of failing bootstrap.
func workspaceFlakeFlags(hasLock bool) string {
	if hasLock {
		return "--no-write-lock-file"
	}
	log.Printf("[supply-chain] WARNING workspace flake.lock is missing; flake inputs are unpinned")
	return ""
}

// startGatewayWithFlake starts the gateway, optionally inside the flake environment.
func startGatewayWithFlake(useFlake bool) (*exec.Cmd, error) {
	if !useFlake {
		// No flake, use normal gateway start
		return startGateway()
	}

	log.Printf("[bootstrap] starting OpenClaw gateway inside nix develop via flake-run...")

	// Set env vars that suppress respawn / bonjour.
	os.Setenv("OPENCLAW_NO_RESPAWN", "1")
	os.Setenv("OPENCLAW_DISABLE_BONJOUR", "1")

	home, _ := os.UserHomeDir()
	logFile := filepath.Join(home, "openclaw-gateway.log")

	// Use the wrapper (created and pre-evaluated during setupFlakeEnvironmentSync).
	// This is consistent with how workflow run commands and other tools are invoked.
	script := `~/.elasticclaw/flake-run openclaw gateway run`

	cmd := exec.Command("bash", "-c", script)
	cmd.Env = os.Environ()
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("open gateway log: %w", err)
	}
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		f.Close()
		return nil, fmt.Errorf("start gateway in nix develop: %w", err)
	}
	f.Close()
	log.Printf("[bootstrap] gateway PID %d (in nix develop), waiting for health...", cmd.Process.Pid)

	// Poll /healthz up to 60s.
	for i := 0; i < 60; i++ {
		time.Sleep(time.Second)
		if checkGateway("localhost:18789") {
			log.Printf("[bootstrap] gateway ready after %ds", i+1)
			return cmd, nil
		}
	}
	// Not fatal — bridge will retry.
	log.Printf("[bootstrap] WARNING: gateway did not respond in 60s — continuing anyway")
	return cmd, nil
}

// installNodeGit installs Node.js 24 and git via apt.
func installNodeGit() error {
	log.Printf("[bootstrap] installing Node.js 24 + git...")
	return runShell(nodeGitInstallScript)
}

// nodeGitInstallScript fails unless the node left on PATH satisfies
// cliversion.NodeCompatibleRange: OpenClaw's npm preinstall aborts outside its
// engines range, and older patches carry CVE-2026-111497. apt can succeed
// without upgrading, and another node can shadow the apt one, so the result is
// checked again after the install.
var nodeGitInstallScript = fmt.Sprintf(`
set -euo pipefail
node_compatible() {
  command -v node >/dev/null 2>&1 && %s
}
if command -v git >/dev/null 2>&1 && command -v npm >/dev/null 2>&1 && node_compatible; then
  echo "Node: $(node --version)"
  echo "Git: $(git --version)"
  exit 0
fi
# Single apt-get update then install everything in one pass to avoid
# dpkg state corruption from multiple overlapping install calls.
sudo apt-get update -qq
sudo apt-get install -y --fix-broken curl ca-certificates git gnupg
if ! command -v npm >/dev/null 2>&1 || ! node_compatible; then
  if [ ! -f /etc/apt/sources.list.d/nodesource.sources ] && [ ! -f /etc/apt/sources.list.d/nodesource.list ]; then
    sudo mkdir -p /etc/apt/keyrings
    %s
    echo "deb [signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_24.x nodistro main" | \
      sudo tee /etc/apt/sources.list.d/nodesource.list > /dev/null
  fi
  sudo apt-get update -qq
  sudo apt-get install -y --fix-broken nodejs
fi
if ! node_compatible; then
  echo "Node $(node --version 2>/dev/null || echo 'not found') does not satisfy %s (CVE-2026-111497)" >&2
  exit 1
fi
echo "Node: $(node --version)"
echo "Git: $(git --version)"
`, cliversion.NodeCompatibleCheck, cliversion.VerifiedAPTKeyScript("https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key", "/etc/apt/keyrings/nodesource.gpg", cliversion.NodeSourceKeyFingerprint, "sudo "), cliversion.NodeCompatibleRange)

const openClawVersion = cliversion.OpenClawVersion
const codexPluginVersion = cliversion.CodexPluginVersion
const codexCLIVersion = cliversion.CodexCLIVersion
const grokCLIVersion = cliversion.GrokCLIVersion

// ensureUserNPMBinOnPath configures a user-owned npm prefix and makes binaries
// installed there visible to this process and every child process it starts.
// Some provider images run the bridge as an unprivileged user without sudo.
func ensureUserNPMBinOnPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	if strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("resolve user home: empty path")
	}

	prefix := filepath.Join(home, ".local")
	binDir := filepath.Join(prefix, "bin")
	pathEntries := filepath.SplitList(os.Getenv("PATH"))
	if len(pathEntries) > 0 && pathEntries[0] == binDir {
		return prefix, nil
	}
	pathEntries = append([]string{binDir}, pathEntries...)
	if err := os.Setenv("PATH", strings.Join(pathEntries, string(os.PathListSeparator))); err != nil {
		return "", fmt.Errorf("prepend user npm bin to PATH: %w", err)
	}
	return prefix, nil
}

func installUserNPMPackage(spec string, opts ...string) error {
	prefix, err := ensureUserNPMBinOnPath()
	if err != nil {
		return err
	}
	flags := ""
	if len(opts) > 0 {
		flags = " " + strings.Join(opts, " ")
	}
	return runShell(fmt.Sprintf(
		"npm install -g --prefix %s %s%s",
		shellQuote(prefix),
		shellQuote(spec),
		flags,
	))
}

// installedOpenClawVersion reads the package behind the executable on PATH.
func installedOpenClawVersion() (string, error) {
	_, version, err := installedOpenClawPackage()
	return version, err
}

// installedOpenClawPackage returns the package directory and version behind
// the openclaw executable on PATH.
func installedOpenClawPackage() (string, string, error) {
	binary, err := exec.LookPath("openclaw")
	if err != nil {
		return "", "", err
	}
	binary, err = filepath.EvalSymlinks(binary)
	if err != nil {
		return "", "", err
	}
	for dir := filepath.Dir(binary); ; dir = filepath.Dir(dir) {
		data, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err == nil {
			var pkg struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			}
			if err := json.Unmarshal(data, &pkg); err != nil {
				return "", "", err
			}
			if pkg.Name == "openclaw" {
				return dir, pkg.Version, nil
			}
		}
		if filepath.Dir(dir) == dir {
			return "", "", fmt.Errorf("openclaw package.json not found")
		}
	}
}

// openClawInstalledFromLock reports whether the runtime holding pkgDir
// (<runtime>/node_modules/openclaw) finished `npm ci` from the embedded lock.
func openClawInstalledFromLock(pkgDir string) bool {
	runtimeDir := filepath.Dir(filepath.Dir(pkgDir))
	marker, err := os.ReadFile(filepath.Join(runtimeDir, cliversion.OpenClawInstallMarker))
	if err != nil || strings.TrimSpace(string(marker)) != cliversion.OpenClawLockSHA256() {
		return false
	}
	lock, err := os.ReadFile(filepath.Join(runtimeDir, "package-lock.json"))
	return err == nil && bytes.Equal(lock, cliversion.OpenClawPackageLock)
}

// installOpenClaw installs the pinned OpenClaw CLI from the embedded lockfile.
func installOpenClaw() error {
	prefix, err := ensureUserNPMBinOnPath()
	if err != nil {
		return err
	}
	if pkgDir, version, err := installedOpenClawPackage(); err == nil {
		if version == openClawVersion && openClawInstalledFromLock(pkgDir) {
			log.Printf("[bootstrap] OpenClaw already installed: %s", version)
			return nil
		}
		log.Printf("[bootstrap] OpenClaw %s at %s is not a complete locked install, installing pinned %s", version, pkgDir, openClawVersion)
	}
	log.Printf("[bootstrap] installing openclaw@%s...", openClawVersion)
	runtimeDir := filepath.Join(prefix, "lib", "openclaw-runtime")
	if err := os.MkdirAll(runtimeDir, 0755); err != nil {
		return fmt.Errorf("prepare openclaw runtime: %w", err)
	}
	markerPath := filepath.Join(runtimeDir, cliversion.OpenClawInstallMarker)
	if err := os.Remove(markerPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove openclaw install marker: %w", err)
	}
	for name, data := range map[string][]byte{
		"package.json":      cliversion.OpenClawPackageJSON,
		"package-lock.json": cliversion.OpenClawPackageLock,
	} {
		if err := os.WriteFile(filepath.Join(runtimeDir, name), data, 0644); err != nil {
			return fmt.Errorf("write openclaw %s: %w", name, err)
		}
	}
	// No --ignore-scripts: npm 11 runs the lifecycle scripts, while npm 12
	// blocks them unless allowScripts covers them. The install works either
	// way: the scripts only prune stale dist files on upgrades and build native
	// addons that already ship prebuilds.
	if err := runShell("cd " + shellQuote(runtimeDir) + " && npm ci --no-audit --no-fund"); err != nil {
		return fmt.Errorf("npm ci openclaw: %w", err)
	}
	if err := os.WriteFile(markerPath, []byte(cliversion.OpenClawLockSHA256()+"\n"), 0644); err != nil {
		return fmt.Errorf("write openclaw install marker: %w", err)
	}
	binDir := filepath.Join(prefix, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return fmt.Errorf("prepare openclaw bin: %w", err)
	}
	binPath := filepath.Join(binDir, "openclaw")
	if err := os.Remove(binPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove old openclaw bin: %w", err)
	}
	if err := os.Symlink(filepath.Join(runtimeDir, "node_modules", ".bin", "openclaw"), binPath); err != nil {
		return fmt.Errorf("link openclaw bin: %w", err)
	}
	version, err := installedOpenClawVersion()
	if err != nil {
		return fmt.Errorf("verify openclaw install: %w", err)
	}
	if version != openClawVersion {
		return fmt.Errorf("verify openclaw install: got %q, want version %s", version, openClawVersion)
	}
	log.Printf("[bootstrap] OpenClaw: %s", version)
	return nil
}

func cliCodingProviderForModel(model string) string {
	switch {
	case strings.HasPrefix(model, "codex/"):
		return "codex"
	case strings.HasPrefix(model, "grok/"):
		return "grok"
	default:
		return ""
	}
}

func installNPMCLI(packageName, version, binaryName string) error {
	if strings.TrimSpace(version) == "" {
		return fmt.Errorf("empty version for %s", packageName)
	}
	spec := packageName + "@" + version
	log.Printf("[bootstrap] installing %s...", spec)
	if err := installUserNPMPackage(spec, "--ignore-scripts"); err != nil {
		return fmt.Errorf("npm install %s: %w", spec, err)
	}
	out, err := exec.Command(binaryName, "--version").CombinedOutput()
	if err != nil {
		log.Printf("[bootstrap] %s version check warning: %v: %s", binaryName, err, strings.TrimSpace(string(out)))
		return nil
	}
	log.Printf("[bootstrap] %s: %s", binaryName, strings.TrimSpace(string(out)))
	return nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func restoreCLIModelAuth() error {
	state := strings.TrimSpace(os.Getenv("ELASTICCLAW_MODEL_AUTH_STATE"))
	if state == "" {
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(state)
	if err != nil {
		return fmt.Errorf("decode auth state: %w", err)
	}
	var bundle cliAuthBundle
	if err := json.Unmarshal(data, &bundle); err != nil {
		return fmt.Errorf("parse auth state: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home dir: %w", err)
	}
	for rel, encoded := range bundle.Files {
		clean := filepath.Clean(rel)
		if clean == "." || filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || clean == ".." {
			continue
		}
		content, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return fmt.Errorf("decode auth file %s: %w", rel, err)
		}
		path := filepath.Join(home, clean)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return fmt.Errorf("create auth dir %s: %w", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, content, 0600); err != nil {
			return fmt.Errorf("write auth file %s: %w", rel, err)
		}
	}
	if os.Getenv("ELASTICCLAW_MODEL_AUTH_PROVIDER") == "grok" {
		if err := migrateGrokOAuthToOpenClaw(home); err != nil {
			return fmt.Errorf("migrate Grok OAuth to OpenClaw: %w", err)
		}
	}
	log.Printf("[bootstrap] restored %d CLI auth files for %s", len(bundle.Files), os.Getenv("ELASTICCLAW_MODEL_AUTH_PROVIDER"))
	return nil
}

func migrateGrokOAuthToOpenClaw(home string) error {
	type grokAuthEntry struct {
		Key          string `json:"key"`
		RefreshToken string `json:"refresh_token"`
		ExpiresAt    string `json:"expires_at"`
		Email        string `json:"email"`
		UserID       string `json:"user_id"`
		OIDCIssuer   string `json:"oidc_issuer"`
	}

	data, err := os.ReadFile(filepath.Join(home, ".grok", "auth.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var grokAuth map[string]grokAuthEntry
	if err := json.Unmarshal(data, &grokAuth); err != nil {
		return fmt.Errorf("parse Grok auth: %w", err)
	}
	var selected grokAuthEntry
	for _, entry := range grokAuth {
		if entry.Key != "" && entry.RefreshToken != "" {
			selected = entry
			break
		}
	}
	if selected.Key == "" || selected.RefreshToken == "" {
		return nil
	}

	expires := int64(0)
	if parsed, err := time.Parse(time.RFC3339Nano, selected.ExpiresAt); err == nil {
		expires = parsed.UnixMilli()
	}
	issuer := strings.TrimRight(selected.OIDCIssuer, "/")
	if issuer == "" {
		issuer = "https://auth.x.ai"
	}
	credential := map[string]interface{}{
		"type":          "oauth",
		"provider":      "xai",
		"access":        selected.Key,
		"refresh":       "elasticclaw-managed",
		"expires":       expires,
		"issuer":        issuer,
		"tokenEndpoint": issuer + "/oauth2/token",
	}
	if selected.Email != "" {
		credential["email"] = selected.Email
	}
	if selected.UserID != "" {
		credential["accountId"] = selected.UserID
	}

	authPath := filepath.Join(home, ".openclaw", "agents", "main", "agent", "auth-profiles.json")
	authStore := map[string]interface{}{}
	if existing, err := os.ReadFile(authPath); err == nil {
		if err := json.Unmarshal(existing, &authStore); err != nil {
			return fmt.Errorf("parse OpenClaw auth profiles: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	profiles, _ := authStore["profiles"].(map[string]interface{})
	if profiles == nil {
		profiles = map[string]interface{}{}
	}
	profiles["xai:default"] = credential
	authStore["version"] = 1
	authStore["profiles"] = profiles

	encoded, err := json.MarshalIndent(authStore, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if err := os.MkdirAll(filepath.Dir(authPath), 0700); err != nil {
		return err
	}
	tempPath := authPath + ".tmp"
	if err := os.WriteFile(tempPath, encoded, 0600); err != nil {
		return err
	}
	if err := os.Rename(tempPath, authPath); err != nil {
		return err
	}
	return nil
}

func installSelectedCodingModelCLI() error {
	model := envOr("OPENCLAW_DEFAULT_MODEL", "")
	switch cliCodingProviderForModel(model) {
	case "codex":
		return installNPMCLI("@openai/codex", codexCLIVersion, "codex")
	case "grok":
		return installNPMCLI("@xai-official/grok", grokCLIVersion, "grok")
	default:
		return nil
	}
}

// codexPluginInfo is what OpenClaw reports for the installed codex plugin.
// Only origin "global" (a registry install) may register the Codex agent
// harness and the reserved /codex command.
type codexPluginInfo struct {
	Version string `json:"version"`
	Origin  string `json:"origin"`
	RootDir string `json:"rootDir"`
}

func installedCodexPlugin() (codexPluginInfo, error) {
	out, err := exec.Command("openclaw", "plugins", "info", "codex", "--json").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return codexPluginInfo{}, fmt.Errorf("openclaw plugins info codex: %w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return codexPluginInfo{}, fmt.Errorf("openclaw plugins info codex: %w", err)
	}
	var info struct {
		codexPluginInfo
		Plugin codexPluginInfo `json:"plugin"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return codexPluginInfo{}, err
	}
	// Current OpenClaw nests the record under "plugin"; older output is flat.
	if info.Plugin.Version != "" {
		return info.Plugin, nil
	}
	return info.codexPluginInfo, nil
}

// verifyCodexPluginDeps checks the managed npm root OpenClaw installed the
// plugin into against the embedded lock: every locked package must be in the
// root's package-lock.json with the same version and integrity, and installed
// at that version. Optional packages for other platforms may be absent.
func verifyCodexPluginDeps(pluginRootDir string) error {
	const pluginSuffix = "/node_modules/@openclaw/codex"
	rootDir := filepath.ToSlash(filepath.Clean(pluginRootDir))
	if !strings.HasSuffix(rootDir, pluginSuffix) {
		return fmt.Errorf("Codex plugin root %q is not inside an npm root", pluginRootDir)
	}
	root := filepath.FromSlash(strings.TrimSuffix(rootDir, pluginSuffix))
	type lockEntry struct {
		Version   string `json:"version"`
		Integrity string `json:"integrity"`
		Optional  bool   `json:"optional"`
	}
	type lockFile struct {
		Packages map[string]lockEntry `json:"packages"`
	}
	var want, got lockFile
	if err := json.Unmarshal(cliversion.CodexPluginPackageLock, &want); err != nil {
		return fmt.Errorf("parse embedded Codex plugin lock: %w", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "package-lock.json"))
	if err != nil {
		return fmt.Errorf("read Codex plugin lock: %w", err)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		return fmt.Errorf("parse Codex plugin lock %s: %w", filepath.Join(root, "package-lock.json"), err)
	}
	names := make([]string, 0, len(want.Packages))
	for name := range want.Packages {
		if name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		w := want.Packages[name]
		g, ok := got.Packages[name]
		if !ok {
			return fmt.Errorf("Codex plugin dependency %s missing from %s", name, root)
		}
		if g.Version != w.Version || g.Integrity != w.Integrity {
			return fmt.Errorf("Codex plugin dependency %s locked as %s (%s), want %s (%s)", name, g.Version, g.Integrity, w.Version, w.Integrity)
		}
		manifest, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name), "package.json"))
		if os.IsNotExist(err) && w.Optional {
			continue
		}
		if err != nil {
			return fmt.Errorf("Codex plugin dependency %s not installed: %w", name, err)
		}
		var installed struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(manifest, &installed); err != nil || installed.Version != w.Version {
			return fmt.Errorf("Codex plugin dependency %s installed as %q, want %s", name, installed.Version, w.Version)
		}
	}
	return nil
}

func installSelectedModelPlugin() error {
	if strings.TrimSpace(os.Getenv("ELASTICCLAW_LLM_PROVIDER")) != "codex" {
		return nil
	}
	version := codexPluginVersion
	if strings.TrimSpace(version) == "" {
		return fmt.Errorf("empty version for @openclaw/codex")
	}
	if info, err := installedCodexPlugin(); err == nil && info.Version == version && info.Origin == "global" {
		if err := verifyCodexPluginDeps(info.RootDir); err != nil {
			return fmt.Errorf("verify installed Codex plugin: %w", err)
		}
		log.Printf("[bootstrap] Codex plugin already installed: %s", version)
		return nil
	}
	spec := "npm:@openclaw/codex@" + version
	log.Printf("[bootstrap] installing %s...", spec)
	// --force replaces an installed plugin of another version.
	if out, err := exec.Command("openclaw", "plugins", "install", spec, "--pin", "--force").CombinedOutput(); err != nil {
		return fmt.Errorf("install %s: %w: %s", spec, err, strings.TrimSpace(string(out)))
	}
	info, err := installedCodexPlugin()
	if err != nil {
		return fmt.Errorf("verify Codex plugin install: %w", err)
	}
	if info.Version != version || info.Origin != "global" {
		return fmt.Errorf("verify Codex plugin install: got version %q origin %q, want %s from the registry (origin global)", info.Version, info.Origin, version)
	}
	if err := verifyCodexPluginDeps(info.RootDir); err != nil {
		return fmt.Errorf("verify Codex plugin install: %w", err)
	}
	log.Printf("[bootstrap] Codex plugin: %s", version)
	return nil
}

func syncOpenClawAPIKeyAuth() error {
	script := strings.TrimSpace(os.Getenv("ELASTICCLAW_API_KEY_AUTH_SYNC"))
	if script == "" {
		return nil
	}
	log.Printf("[bootstrap] syncing OpenClaw API-key auth...")
	if err := runShell(script); err != nil {
		return fmt.Errorf("sync OpenClaw API-key auth: %w", err)
	}
	return nil
}

func syncOpenClawOAuthAuth() error {
	script := strings.TrimSpace(os.Getenv("ELASTICCLAW_OAUTH_AUTH_SYNC"))
	if script == "" {
		return nil
	}
	log.Printf("[bootstrap] syncing OpenClaw OAuth auth...")
	if err := runShell(script); err != nil {
		return fmt.Errorf("sync OpenClaw OAuth auth: %w", err)
	}
	return nil
}

type managedModelAuthCredential struct {
	Provider string `json:"provider"`
	Access   string `json:"access"`
	Expires  int64  `json:"expires"`
}

const managedGrokAuthSyncInterval = 5 * time.Minute

func applyManagedGrokOAuthCredential(credential managedModelAuthCredential) error {
	if credential.Provider != "xai" || credential.Access == "" || credential.Expires <= 0 {
		return fmt.Errorf("managed Grok credential response is incomplete")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home dir: %w", err)
	}
	if err := writeManagedGrokCredentialToOpenClaw(home, credential); err != nil {
		return err
	}
	if err := writeManagedGrokCredentialToCLI(home, credential); err != nil {
		return fmt.Errorf("update local Grok credential: %w", err)
	}
	return nil
}

func writeManagedGrokCredentialToOpenClaw(home string, credential managedModelAuthCredential) error {
	dbPath := filepath.Join(home, ".openclaw", "agents", "main", "agent", "openclaw-agent.sqlite")
	db, err := sql.Open("sqlite", dbPath+"?_txlock=immediate&_pragma=busy_timeout(5000)")
	if err != nil {
		return fmt.Errorf("open OpenClaw auth database: %w", err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin OpenClaw auth update: %w", err)
	}
	defer tx.Rollback()
	var storeJSON string
	if err := tx.QueryRow(`SELECT store_json FROM auth_profile_store WHERE store_key='primary'`).Scan(&storeJSON); err != nil {
		return fmt.Errorf("read OpenClaw auth store: %w", err)
	}
	var store map[string]any
	if err := json.Unmarshal([]byte(storeJSON), &store); err != nil {
		return fmt.Errorf("parse OpenClaw auth store: %w", err)
	}
	profiles, _ := store["profiles"].(map[string]any)
	if profiles == nil {
		profiles = map[string]any{}
		store["profiles"] = profiles
	}
	profile, _ := profiles["xai:default"].(map[string]any)
	if profile == nil {
		profile = map[string]any{}
	}
	profile["type"] = "oauth"
	profile["provider"] = "xai"
	profile["access"] = credential.Access
	profile["refresh"] = "elasticclaw-managed"
	profile["expires"] = credential.Expires
	profiles["xai:default"] = profile
	updated, err := json.Marshal(store)
	if err != nil {
		return fmt.Errorf("encode OpenClaw auth store: %w", err)
	}
	if _, err := tx.Exec(`UPDATE auth_profile_store SET store_json=?, updated_at=? WHERE store_key='primary'`, string(updated), time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("write OpenClaw auth store: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit OpenClaw auth update: %w", err)
	}
	return nil
}

func writeManagedGrokCredentialToCLI(home string, credential managedModelAuthCredential) error {
	authPath := filepath.Join(home, ".grok", "auth.json")
	data, err := os.ReadFile(authPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		return err
	}
	const canonicalCredential = "https://auth.x.ai::b1a00492-073a-47ea-816f-4c329264a828"
	entry, ok := document[canonicalCredential].(map[string]any)
	if !ok {
		return fmt.Errorf("Grok auth file has no canonical xAI OAuth credential")
	}
	entry["key"] = credential.Access
	entry["refresh_token"] = "elasticclaw-managed"
	entry["expires_at"] = time.UnixMilli(credential.Expires).UTC().Format(time.RFC3339Nano)
	updated, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	updated = append(updated, '\n')
	tempPath := authPath + ".tmp"
	if err := os.WriteFile(tempPath, updated, 0600); err != nil {
		return err
	}
	return os.Rename(tempPath, authPath)
}

var openClawWorkspaceManagedFiles = map[string]bool{
	"elasticclaw-config.yaml": true,
	"SOUL.md":                 true,
	"AGENTS.md":               true,
	"TOOLS.md":                true,
	"IDENTITY.md":             true,
	"USER.md":                 true,
	"MEMORY.md":               true,
	"BOOTSTRAP.md":            true,
	"HEARTBEAT.md":            true,
	"CONTEXT.md":              true,
	"SECRETS.md":              true,
	"TRIGGER_INPUTS.json":     true,
}

// stagedWorkspaceHasCopyableContent reports whether stagedAbs contains any
// non-symlink regular file other than the readiness marker. Empty staged trees
// (wrong hub path, or nothing staged yet) must not wipe the live managed set.
func stagedWorkspaceHasCopyableContent(stagedAbs string) (bool, error) {
	has := false
	err := filepath.Walk(stagedAbs, func(src string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(stagedAbs, src)
		if err != nil {
			return err
		}
		if rel == "." || rel == ".elasticclaw-workspace-ready" {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() {
			return nil
		}
		has = true
		return filepath.SkipAll
	})
	if err != nil {
		return false, err
	}
	return has, nil
}

func syncStagedWorkspaceToOpenClawWorkspace() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home dir: %w", err)
	}
	stagedDir := filepath.Join(home, "workspace")
	activeDir := filepath.Join(home, ".openclaw", "workspace")
	if _, err := os.Stat(stagedDir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat staged workspace: %w", err)
	}
	if err := os.MkdirAll(activeDir, 0700); err != nil {
		return fmt.Errorf("create OpenClaw workspace: %w", err)
	}
	stagedAbs, err := filepath.Abs(stagedDir)
	if err != nil {
		return fmt.Errorf("abs staged workspace: %w", err)
	}
	activeAbs, err := filepath.Abs(activeDir)
	if err != nil {
		return fmt.Errorf("abs OpenClaw workspace: %w", err)
	}
	// Partial staged content still replaces the full managed-file set (so default
	// BOOTSTRAP.md/MEMORY.md do not linger beside template AGENTS.md). Only skip
	// that wipe when staged is empty — e.g. hub wrote to a literal $HOME/~/workspace
	// and left $HOME/workspace bare — which would otherwise trigger
	// WorkspaceVanishedError after removing attested OpenClaw bootstrap files.
	hasStagedContent, err := stagedWorkspaceHasCopyableContent(stagedAbs)
	if err != nil {
		return fmt.Errorf("scan staged workspace: %w", err)
	}
	if hasStagedContent {
		for name := range openClawWorkspaceManagedFiles {
			if err := os.RemoveAll(filepath.Join(activeDir, name)); err != nil {
				return fmt.Errorf("remove stale OpenClaw workspace file %s: %w", name, err)
			}
		}
	} else {
		log.Printf("[bootstrap] staged workspace has no copyable files; preserving live managed OpenClaw workspace files")
	}
	copied := 0
	err = filepath.Walk(stagedAbs, func(src string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(stagedAbs, src)
		if err != nil {
			return err
		}
		if rel == "." || rel == ".elasticclaw-workspace-ready" {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			log.Printf("[bootstrap] skipping workspace symlink %s", rel)
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dest := filepath.Join(activeAbs, rel)
		if dest != activeAbs && !strings.HasPrefix(dest, activeAbs+string(filepath.Separator)) {
			return fmt.Errorf("workspace path escapes OpenClaw workspace: %s", rel)
		}
		if info.IsDir() {
			return os.MkdirAll(dest, 0700)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return fmt.Errorf("read staged workspace file %s: %w", rel, err)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return fmt.Errorf("create OpenClaw workspace dir for %s: %w", rel, err)
		}
		mode := info.Mode().Perm()
		if mode == 0 {
			mode = 0600
		}
		if err := os.WriteFile(dest, data, mode); err != nil {
			return fmt.Errorf("write OpenClaw workspace file %s: %w", rel, err)
		}
		copied++
		return nil
	})
	if err != nil {
		return err
	}
	log.Printf("[bootstrap] synced %d staged workspace files into %s", copied, activeDir)

	// Nix flakes require flake.nix/flake.lock to be tracked by git when the
	// workspace directory is a git repo. Ensure they are staged so subsequent
	// nix develop / flake-run invocations can evaluate the flake.
	if _, err := os.Stat(filepath.Join(activeDir, ".git")); err == nil {
		for _, name := range []string{"flake.nix", "flake.lock"} {
			p := filepath.Join(activeDir, name)
			if _, err := os.Stat(p); err == nil {
				if err := runShell(fmt.Sprintf("cd %q && git add %q", activeDir, name)); err != nil {
					log.Printf("[bootstrap] warning: git add %s: %v", name, err)
				}
			}
		}
	}
	return nil
}

type bootstrapRepoAccess struct {
	Repo        string `json:"repo"`
	Permissions string `json:"permissions"`
	Clone       *bool  `json:"clone,omitempty"`
}

func shouldCloneRepo(repo bootstrapRepoAccess) bool {
	if repo.Clone != nil && !*repo.Clone {
		return false
	}
	return true
}

func configuredGitHubRepos() ([]bootstrapRepoAccess, error) {
	raw := strings.TrimSpace(os.Getenv("ELASTICCLAW_GITHUB_REPOS"))
	if raw == "" || raw == "[]" {
		return nil, nil
	}
	var repos []bootstrapRepoAccess
	if err := json.Unmarshal([]byte(raw), &repos); err != nil {
		return nil, fmt.Errorf("parse ELASTICCLAW_GITHUB_REPOS: %w", err)
	}
	out := repos[:0]
	for _, repo := range repos {
		repo.Repo = strings.TrimSpace(repo.Repo)
		if repo.Repo != "" {
			out = append(out, repo)
		}
	}
	return out, nil
}

func repoDirectoryName(repo string) string {
	parts := strings.Split(repo, "/")
	if len(parts) == 0 {
		return repo
	}
	name := strings.TrimSpace(parts[len(parts)-1])
	return strings.TrimSuffix(name, ".git")
}

func dockerGitHubCredentialHelperBinary(tokenEndpoint string) string {
	return strings.ReplaceAll(`#!/bin/sh
set -eu
claw_token="${ELASTICCLAW_CLAW_TOKEN:-}"
if [ -z "$claw_token" ]; then
  echo "ELASTICCLAW_CLAW_TOKEN is required for GitHub credentials" >&2
  exit 1
fi
# Git credential helpers receive the target URL as key=value lines on stdin.
# Extract the path so we can ask the hub for a token scoped to this repo.
repo=""
while IFS= read -r line && [ -n "$line" ]; do
  case "$line" in
    path=*)
      repo="${line#path=}"
      repo="${repo%.git}"
      repo="${repo#/}"
      ;;
  esac
done
response="$(curl -sS --max-time 35 --get --data-urlencode "claw_token=$claw_token" ${repo:+--data-urlencode "repo=$repo"} __TOKEN_ENDPOINT__)"
token="$(printf '%s' "$response" | sed -n 's/.*"token"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"
if [ -z "$token" ]; then
  echo "GitHub token response did not include token" >&2
  printf '%s\n' "$response" >&2
  exit 1
fi
printf 'protocol=https\n'
printf 'host=github.com\n'
printf 'username=x-access-token\n'
printf 'password=%s\n' "$token"
`, "__TOKEN_ENDPOINT__", shellQuote(tokenEndpoint))
}

func dockerGitHubCredentialHelperScript(tokenEndpoint string) string {
	return fmt.Sprintf(`set -euo pipefail
if ! command -v git >/dev/null 2>&1; then
  echo "git is required to clone configured repositories" >&2
  exit 1
fi
if ! command -v curl >/dev/null 2>&1; then
  echo "curl is required to refresh GitHub credentials" >&2
  exit 1
fi
if ! command -v sed >/dev/null 2>&1; then
  echo "sed is required to parse GitHub credential responses" >&2
  exit 1
fi
helper_dir="${HOME}/.elasticclaw/bin"
helper_path="${helper_dir}/elasticclaw-git-credentials"
mkdir -p "$helper_dir"
old_umask="$(umask)"
umask 0077
cat > "$helper_path" << 'CREDEOF'
%s
CREDEOF
umask "$old_umask"
chmod 0700 "$helper_path"
git config --global --unset-all credential.helper >/dev/null 2>&1 || true
git config --global credential.helper "!$helper_path"
git config --global credential.useHttpPath true
git config --global --get-all credential.helper | grep -Fx "!$helper_path" >/dev/null
# Feed the helper a minimal credential request so it reads stdin and exits cleanly.
helper_check="$(printf 'protocol=https\nhost=github.com\n\n' | "$helper_path" 2>&1)" || {
  echo "GitHub credential helper failed during bootstrap:" >&2
  printf '%%s\n' "$helper_check" >&2
  exit 1
}
printf '%%s\n' "$helper_check" | grep -Fx 'username=x-access-token' >/dev/null || {
  echo "GitHub credential helper did not output 'username=x-access-token'" >&2
  exit 1
}
printf '%%s\n' "$helper_check" | grep -E '^password=.' >/dev/null || {
  echo "GitHub credential helper did not output a password" >&2
  exit 1
}
credential_check="$(printf 'protocol=https\nhost=github.com\n\n' | GIT_TERMINAL_PROMPT=0 git credential fill 2>&1)" || {
  echo "git credential fill failed after helper registration:" >&2
  git config --global --get-all credential.helper >&2 || true
  printf '%%s\n' "$credential_check" >&2
  exit 1
}
printf '%%s\n' "$credential_check" | grep -Fx 'username=x-access-token' >/dev/null
printf '%%s\n' "$credential_check" | grep -E '^password=.' >/dev/null
`, dockerGitHubCredentialHelperBinary(tokenEndpoint))
}

func installDockerGitHubCredentialHelper() error {
	repos, err := configuredGitHubRepos()
	if err != nil {
		return err
	}
	if len(repos) == 0 {
		return nil
	}
	hubURL := strings.TrimRight(os.Getenv("ELASTICCLAW_HUB_URL"), "/")
	clawID := os.Getenv("ELASTICCLAW_CLAW_ID")
	clawToken := os.Getenv("ELASTICCLAW_CLAW_TOKEN")
	if hubURL == "" || clawID == "" || clawToken == "" {
		return fmt.Errorf("GitHub repositories configured but hub URL, claw ID, or claw token is missing")
	}
	script := dockerGitHubCredentialHelperScript(hubURL + "/api/github/token/" + url.PathEscape(clawID))
	if err := runShell(script); err != nil {
		return fmt.Errorf("install GitHub credential helper: %w", err)
	}
	log.Printf("[bootstrap] GitHub credential helper installed for %d configured repositories", len(repos))
	return nil
}

func dockerGitHubCloneScript(workspaceDir string, repos []bootstrapRepoAccess) string {
	if len(repos) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("set -euo pipefail\n")
	b.WriteString("export GIT_TERMINAL_PROMPT=0\n")
	fmt.Fprintf(&b, "cd %s\n", shellQuote(workspaceDir))
	b.WriteString("git config --global --get credential.helper >/dev/null\n")
	for _, repo := range repos {
		if isRepositoryPattern(repo.Repo) || !shouldCloneRepo(repo) {
			continue
		}
		dir := repoDirectoryName(repo.Repo)
		cloneURL := "https://github.com/" + repo.Repo + ".git"
		fmt.Fprintf(&b, "echo %s\n", shellQuote("[bootstrap] cloning "+repo.Repo+" into "+dir))
		// A checkpoint restore recreates the directory without .git; give it a
		// fresh git dir so git does not resolve to an enclosing repo, and keep
		// the restored files instead of resetting them to origin.
		fmt.Fprintf(&b, "if [ ! -d %s ]; then git clone %s %s; elif [ ! -e %s/.git ]; then tmp=\"$(mktemp -d)\"; git clone --no-checkout %s \"$tmp/repo\"; mv \"$tmp/repo/.git\" %s/.git; rm -rf \"$tmp\"; git -C %s reset -q; else git -C %s remote set-url origin %s || true; git -C %s fetch origin; branch=\"$(git -C %s symbolic-ref --short refs/remotes/origin/HEAD 2>/dev/null | sed 's#^origin/##')\"; if [ -z \"$branch\" ]; then branch=\"$(git -C %s rev-parse --abbrev-ref HEAD)\"; fi; git -C %s reset --hard \"origin/$branch\"; fi\n",
			shellQuote(dir), shellQuote(cloneURL), shellQuote(dir),
			shellQuote(dir), shellQuote(cloneURL), shellQuote(dir), shellQuote(dir),
			shellQuote(dir), shellQuote(cloneURL), shellQuote(dir), shellQuote(dir), shellQuote(dir), shellQuote(dir))
		fmt.Fprintf(&b, "test -d %s\n", shellQuote(filepath.Join(dir, ".git")))
	}
	return b.String()
}

func isRepositoryPattern(repo string) bool {
	return strings.ContainsAny(repo, "*?[")
}

func cloneConfiguredGitHubRepos() error {
	repos, err := configuredGitHubRepos()
	if err != nil {
		return err
	}
	if len(repos) == 0 {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home dir: %w", err)
	}
	workspaceDir := filepath.Join(home, ".openclaw", "workspace")
	if err := os.MkdirAll(workspaceDir, 0700); err != nil {
		return fmt.Errorf("create OpenClaw workspace: %w", err)
	}
	if err := runShell(dockerGitHubCloneScript(workspaceDir, repos)); err != nil {
		return fmt.Errorf("clone configured repositories: %w", err)
	}
	log.Printf("[bootstrap] cloned or updated %d configured repositories", len(repos))
	return nil
}

// configureOpenClaw patches ~/.openclaw/openclaw.json with model, LLM keys,
// gateway auth, and disables the bonjour plugin.
func configureOpenClaw() error {
	log.Printf("[bootstrap] configuring OpenClaw...")

	// Collect all ELASTICCLAW_PROVIDER_CONFIG env var lines into the python script.
	// ELASTICCLAW_PROVIDER_CONFIG_B64 holds a base64-encoded python snippet that
	// was generated by the hub (the same snippet buildOpenClawProviderConfig returned).
	// If it's not set, we fall back to a minimal config patch.
	providerSnippet := os.Getenv("ELASTICCLAW_PROVIDER_CONFIG")

	gatewayPassword := os.Getenv("ELASTICCLAW_GATEWAY_PASSWORD")
	if gatewayPassword == "" {
		gatewayPassword = os.Getenv("OPENCLAW_GATEWAY_PASSWORD")
	}
	if gatewayPassword != "" {
		os.Setenv("OPENCLAW_GATEWAY_PASSWORD", gatewayPassword)
	}
	defaultModel := envOr("OPENCLAW_DEFAULT_MODEL", "anthropic/claude-sonnet-4-6")
	log.Printf("[bootstrap] OpenClaw config model=%q config_patch=%t gateway_password=%t", defaultModel, providerSnippet != "", gatewayPassword != "")

	// Build the python config patch.
	// The provider snippet (if any) patches openclaw.json: sets the agent default
	// model, strips the legacy top-level models catalog, and configures the gateway.
	var configPy string
	if providerSnippet != "" {
		// providerSnippet is the full python << 'PYEOF' ... PYEOF block from the hub.
		// We run it as a subprocess.
		configPy = providerSnippet
	} else {
		defaultModelJSON, _ := json.Marshal(defaultModel)
		gatewayPasswordJSON, _ := json.Marshal(gatewayPassword)

		// Minimal fallback: just set model + gateway auth.
		configPy = fmt.Sprintf(`python3 <<'PYEOF'
import json, os, sys
path = os.path.expanduser('~/.openclaw/openclaw.json')
try:
    with open(path) as f:
        config = json.load(f)
except:
    config = {}
config.setdefault('agents', {}).setdefault('defaults', {})['model'] = %s
config.setdefault('gateway', {})['bind'] = 'loopback'
config['gateway']['port'] = 18789
gw_password = %s
if gw_password:
    config['gateway']['auth'] = {'mode': 'password', 'password': gw_password}
    config['gateway']['remote'] = {'password': gw_password}
with open(path, 'w') as f:
    json.dump(config, f, indent=2)
print('OpenClaw config patched (minimal)')
PYEOF`, defaultModelJSON, gatewayPasswordJSON)
	}

	if err := runShell(configPy); err != nil {
		return fmt.Errorf("configure openclaw.json: %w", err)
	}

	// Disable bonjour plugin — not supported on Replicated VMs.
	_ = runShell("openclaw plugins disable bonjour 2>/dev/null || true")

	return nil
}

func patchOllamaLocalDevCatalog(baseURL string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home dir: %w", err)
	}
	modelID := ""
	if model := os.Getenv("OPENCLAW_DEFAULT_MODEL"); strings.HasPrefix(model, "ollama/") {
		modelID = strings.TrimPrefix(model, "ollama/")
	}
	catalogPath := filepath.Join(home, ".openclaw", "agents", "main", "agent", "plugins", "ollama", "catalog.json")

	var lastErr error
	for attempt := 0; attempt < 10; attempt++ {
		if err := patchOllamaLocalDevCatalogFile(catalogPath, baseURL, modelID); err == nil {
			log.Printf("[bootstrap] patched Ollama local dev catalog: %s", baseURL)
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("patch Ollama catalog: %w", lastErr)
}

func patchOllamaLocalDevCatalogFile(path, baseURL, modelID string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	var catalog map[string]interface{}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	providers, ok := catalog["providers"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("catalog has no providers object")
	}
	provider, ok := providers["ollama"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("catalog has no ollama provider")
	}

	provider["baseUrl"] = baseURL
	if models, ok := provider["models"].([]interface{}); ok {
		for _, item := range models {
			model, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			if modelID != "" && model["id"] != modelID {
				continue
			}
			model["baseUrl"] = baseURL
			model["contextWindow"] = 32768
			model["maxTokens"] = 1024
			model["params"] = map[string]interface{}{
				"num_ctx":    32768,
				"thinking":   false,
				"keep_alive": "15m",
			}
			compat, ok := model["compat"].(map[string]interface{})
			if !ok {
				compat = map[string]interface{}{}
				model["compat"] = compat
			}
			compat["supportsTools"] = true
			compat["supportsUsageInStreaming"] = true
		}
	}

	patched, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	if err := os.WriteFile(path, patched, 0600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// onboardOpenClaw runs openclaw onboard to initialize the identity/config.
func onboardOpenClaw() error {
	log.Printf("[bootstrap] running openclaw onboard...")

	onboardFlags := os.Getenv("ELASTICCLAW_ONBOARD_FLAGS")
	script := fmt.Sprintf(
		`openclaw onboard --non-interactive --accept-risk --gateway-bind loopback --gateway-port 18789 --skip-daemon --skip-health %s 2>/dev/null || true`,
		onboardFlags,
	)
	return runShell(script)
}

// startGateway starts the openclaw gateway as a background process and waits
// up to 60s for it to become healthy.
func startGateway() (*exec.Cmd, error) {
	log.Printf("[bootstrap] starting OpenClaw gateway...")

	// Set env vars that suppress respawn / bonjour.
	os.Setenv("OPENCLAW_NO_RESPAWN", "1")
	os.Setenv("OPENCLAW_DISABLE_BONJOUR", "1")
	if gatewayPassword := os.Getenv("ELASTICCLAW_GATEWAY_PASSWORD"); gatewayPassword != "" {
		os.Setenv("OPENCLAW_GATEWAY_PASSWORD", gatewayPassword)
	}

	home, _ := os.UserHomeDir()
	logFile := filepath.Join(home, "openclaw-gateway.log")

	cmd := exec.Command("openclaw", "gateway", "run")
	cmd.Env = os.Environ()
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("open gateway log: %w", err)
	}
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		f.Close()
		return nil, fmt.Errorf("start gateway: %w", err)
	}
	f.Close()
	log.Printf("[bootstrap] gateway PID %d, waiting for health...", cmd.Process.Pid)

	// Poll /healthz up to 60s.
	for i := 0; i < 60; i++ {
		time.Sleep(time.Second)
		if checkGateway("localhost:18789") {
			log.Printf("[bootstrap] gateway ready after %ds", i+1)
			return cmd, nil
		}
	}
	// Not fatal — bridge will retry.
	log.Printf("[bootstrap] WARNING: gateway did not respond in 60s — continuing anyway")
	return cmd, nil
}

func stopGateway(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	log.Printf("[bootstrap] stopping initial gateway PID %d...", cmd.Process.Pid)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		log.Printf("[bootstrap] gateway stop warning: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	select {
	case err := <-done:
		if err != nil {
			log.Printf("[bootstrap] gateway stopped: %v", err)
		}
	case <-time.After(10 * time.Second):
		log.Printf("[bootstrap] gateway did not stop after SIGTERM; killing")
		_ = cmd.Process.Kill()
		<-done
	}
}

const (
	gatewayRestartBudget = 3
	gatewayStableUptime  = 60 * time.Second
)

// superviseGatewayLoop waits for a gateway process and replaces it after an
// unexpected exit. Its hooks keep the restart policy testable without starting
// real processes.
func superviseGatewayLoop(wait func() error, restart func() (func() error, int, error), sleep func(time.Duration), now func() time.Time, exited func(), running func(), restarted func() int) {
	attempts := 0
	for {
		startedAt := now()
		if err := wait(); err != nil {
			log.Printf("[supervisor] gateway exited: %v", err)
		} else {
			log.Printf("[supervisor] gateway exited")
		}
		exited()

		if now().Sub(startedAt) >= gatewayStableUptime {
			attempts = 0
		}

		// Retry restarts here instead of re-waiting on the dead process: a
		// failed attempt must not call the stale wait fn again.
		replaced := false
		for attempts < gatewayRestartBudget {
			sleep(2 * time.Second << attempts)
			attempts++
			nextWait, pid, err := restart()
			if err != nil {
				log.Printf("[supervisor] gateway restart attempt %d failed: %v", attempts, err)
				continue
			}

			restartCount := restarted()
			running()
			log.Printf("[supervisor] gateway restarted (pid=%d, restart_count=%d)", pid, restartCount)
			wait = nextWait
			replaced = true
			break
		}
		if !replaced {
			log.Printf("[supervisor] gateway restart budget exhausted after %d attempts — leaving unhealthy for hub watchdog", gatewayRestartBudget)
			return
		}
	}
}

func superviseGateway(gateway *exec.Cmd, hasFlake bool) {
	superviseGatewayLoop(
		gateway.Wait,
		func() (func() error, int, error) {
			cmd, err := startGatewayWithFlake(hasFlake)
			if err != nil {
				return nil, 0, err
			}
			if !checkGateway("localhost:18789") {
				stopGateway(cmd)
				return nil, 0, fmt.Errorf("gateway did not become healthy")
			}
			return cmd.Wait, cmd.Process.Pid, nil
		},
		time.Sleep,
		time.Now,
		markGatewayProcessExited,
		markGatewayProcessRunning,
		incrementGatewayRestartCount,
	)
}

// waitForGatewayStateDB waits up to 120s for the shared state database the
// gateway initializes at startup. OpenClaw 2026.9.x no longer writes
// ~/.openclaw/identity/device.json; the bridge creates the device identity row
// itself on first connect, so database presence is the readiness signal.
func waitForGatewayStateDB() error {
	dbPath, err := openClawStateDBPath()
	if err != nil {
		return err
	}
	log.Printf("[bootstrap] waiting for gateway state db...")
	for i := 0; i < 120; i++ {
		if _, err := os.Stat(dbPath); err == nil {
			log.Printf("[bootstrap] gateway state db ready after %ds", i)
			return nil
		}
		time.Sleep(time.Second)
	}
	log.Printf("[bootstrap] WARNING: gateway state db not found after 120s — bridge will retry on connect")
	return nil
}

// finishNix waits for the background Nix install to complete, updates the
// current PATH, and starts the nix-daemon if needed.
func finishNix(nixDone <-chan error) {
	if nixDone == nil {
		return
	}
	log.Printf("[bootstrap] waiting for Nix install...")
	if err := <-nixDone; err != nil {
		log.Printf("[bootstrap] Nix install error: %v", err)
	}
	profile := "/nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh"
	if _, err := os.Stat(profile); err == nil {
		nixBin := "/nix/var/nix/profiles/default/bin"
		os.Setenv("PATH", nixBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	if err := runShell("pgrep -x nix-daemon"); err != nil {
		// Not running — start it
		// Redirect before & so it does not keep runShell pipes open.
		_ = runShell("sudo /nix/var/nix/profiles/default/bin/nix-daemon >/dev/null 2>&1 &")
		time.Sleep(2 * time.Second)
		os.Setenv("NIX_REMOTE", "daemon")
	}
	// Persist Nix profile for future shells.
	_ = runShell(
		`echo '. /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh 2>/dev/null || true' |` +
			` sudo tee /etc/profile.d/nix.sh > /dev/null`,
	)
	out, _ := exec.Command("nix", "--version").Output()
	log.Printf("[bootstrap] Nix: %s", strings.TrimSpace(string(out)))
}

// hasWorkspaceFlake checks if flake.nix exists in the workspace directory
func hasWorkspaceFlake() bool {
	home, _ := os.UserHomeDir()
	workspaceDir := filepath.Join(home, "workspace")
	flakeNixPath := filepath.Join(workspaceDir, "flake.nix")
	_, err := os.Stat(flakeNixPath)
	return err == nil
}

func waitForWorkspaceReadyIfRequested() error {
	if os.Getenv("ELASTICCLAW_WAIT_FOR_WORKSPACE") != "1" {
		return nil
	}
	home, _ := os.UserHomeDir()
	readyPath := filepath.Join(home, "workspace", ".elasticclaw-workspace-ready")
	log.Printf("[bootstrap] waiting for workspace files at %s...", readyPath)
	for i := 0; i < 300; i++ {
		if _, err := os.Stat(readyPath); err == nil {
			log.Printf("[bootstrap] workspace files ready after %ds", i)
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("workspace files not ready after 300s")
}

// runBootstrap executes all VM bootstrap steps, then returns so the caller
// can continue into the normal bridge connect loop.
func runBootstrap() error {
	log.Printf("[bootstrap] starting claw-bridge bootstrap mode")

	if err := waitForWorkspaceReadyIfRequested(); err != nil {
		return err
	}

	// Check early if we have a workspace flake - this affects how we start the gateway
	hasFlake := hasWorkspaceFlake()
	if hasFlake {
		log.Printf("[bootstrap] flake.nix detected in workspace, will set up flake environment")
	}

	// Step 1: Install Node.js 24 + git (serial)
	if err := installNodeGit(); err != nil {
		return fmt.Errorf("installNodeGit: %w", err)
	}

	// Step 2: Start Nix install in background (if requested or if we have a flake)
	var nixDone <-chan error
	if os.Getenv("ELASTICCLAW_NIX") == "true" || hasFlake {
		// Auto-enable Nix if a flake is present
		nixDone = nixInstallBg()
	}

	// Start finishNix goroutine early. It waits on nixDone and starts the daemon +
	// sets NIX_REMOTE. This ensures the daemon is available before any
	// pre-eval of devShells (flake-run) or gateway start inside nix develop.
	go finishNix(nixDone)

	// Step 2b: Start Docker install in background (if requested)
	var dockerDone <-chan error
	if os.Getenv("ELASTICCLAW_DOCKER") == "true" {
		dockerDone = dockerInstallBg()
	}

	// Step 3: Install OpenClaw (needs Node)
	if err := installOpenClaw(); err != nil {
		return fmt.Errorf("installOpenClaw: %w", err)
	}

	// Step 3b: Install pinned CLI-backed model providers when selected.
	if err := installSelectedCodingModelCLI(); err != nil {
		return fmt.Errorf("installSelectedCodingModelCLI: %w", err)
	}

	if err := restoreCLIModelAuth(); err != nil {
		return fmt.Errorf("restoreCLIModelAuth: %w", err)
	}

	// Step 4: Run openclaw onboard (initializes ~/.openclaw directory)
	home, _ := os.UserHomeDir()
	ocCfgPath := filepath.Join(home, ".openclaw", "openclaw.json")
	if _, err := os.Stat(ocCfgPath); os.IsNotExist(err) {
		if err := onboardOpenClaw(); err != nil {
			log.Printf("[bootstrap] onboard warning: %v (continuing)", err)
		}
	} else {
		log.Printf("[bootstrap] openclaw.json already exists, skipping onboard")
	}
	if err := installSelectedModelPlugin(); err != nil {
		return fmt.Errorf("installSelectedModelPlugin: %w", err)
	}
	if err := syncOpenClawOAuthAuth(); err != nil {
		return err
	}
	if err := syncStagedWorkspaceToOpenClawWorkspace(); err != nil {
		return fmt.Errorf("syncStagedWorkspaceToOpenClawWorkspace: %w", err)
	}

	if err := installDockerGitHubCredentialHelper(); err != nil {
		return fmt.Errorf("installDockerGitHubCredentialHelper: %w", err)
	}
	if err := cloneConfiguredGitHubRepos(); err != nil {
		return fmt.Errorf("cloneConfiguredGitHubRepos: %w", err)
	}
	if err := restoreStagedCheckpoint(); err != nil {
		return fmt.Errorf("restoreStagedCheckpoint: %w", err)
	}

	if err := syncOpenClawAPIKeyAuth(); err != nil {
		return err
	}

	// Step 5: Set up flake environment BEFORE starting gateway if flake.nix exists
	// This ensures the gateway runs inside the flake environment.
	// Fail closed: a bad declared flake must not produce a claw without the declared tools.
	if hasFlake {
		if err := setupFlakeEnvironmentSync(nixDone); err != nil {
			return fmt.Errorf("setup workspace flake: %w", err)
		}
	}

	// Step 6: Start the gateway once so OpenClaw writes its final first-run config.
	// If we have a flake, this will run inside nix develop
	initialGateway, err := startGatewayWithFlake(hasFlake)
	if err != nil {
		return fmt.Errorf("startGateway initial: %w", err)
	}
	stopGateway(initialGateway)

	// Step 7: Configure openclaw.json (model, LLM keys, gateway auth, disable bonjour)
	if err := configureOpenClaw(); err != nil {
		return fmt.Errorf("configureOpenClaw: %w", err)
	}

	// Step 8: Restart gateway and wait for health (inside flake if present)
	gateway, err := startGatewayWithFlake(hasFlake)
	if err != nil {
		return fmt.Errorf("startGateway: %w", err)
	}
	if strings.HasPrefix(envOr("OPENCLAW_DEFAULT_MODEL", ""), "ollama/") {
		if err := patchOllamaLocalDevCatalog("http://ollama:11434"); err != nil {
			log.Printf("[bootstrap] warning: patch Ollama local dev catalog: %v", err)
		} else {
			stopGateway(gateway)
			gateway, err = startGatewayWithFlake(hasFlake)
			if err != nil {
				return fmt.Errorf("restartGateway after Ollama catalog patch: %w", err)
			}
		}
	}
	go superviseGateway(gateway, hasFlake)

	// Step 9: Wait for the gateway state database (device identity readiness)
	if err := waitForGatewayStateDB(); err != nil {
		return fmt.Errorf("waitForGatewayStateDB: %w", err)
	}

	// Step 10: finish Docker (Nix finisher was started early so daemon is ready
	// for any flake pre-eval / nix develop before gateway).
	go finishDocker(dockerDone)

	if notifyFile := os.Getenv("ELASTICCLAW_BOOTSTRAP_NOTIFY_FILE"); notifyFile != "" {
		if err := os.WriteFile(notifyFile, []byte("ok\n"), 0600); err != nil {
			return fmt.Errorf("write bootstrap notify file: %w", err)
		}
	}

	log.Printf("[bootstrap] bootstrap complete — continuing to bridge connect loop")
	return nil
}

// ─── main ────────────────────────────────────────────────────────────────────

// ─── Local HTTP proxy ───────────────────────────────────────────────────────
// The bridge listens on 127.0.0.1:18790 and forwards requests to the hub
// via the existing WS connection. This allows tools inside the sandbox
// to reach explicitly allowed hub APIs without a public hub URL.

type httpProxyReq struct {
	ReqID  string            `json:"req_id"`
	Method string            `json:"method"`
	Path   string            `json:"path"`
	Query  string            `json:"query,omitempty"`
	Body   string            `json:"body,omitempty"`
	Header map[string]string `json:"header,omitempty"`
}

type httpProxyRes struct {
	ReqID  string `json:"req_id"`
	Status int    `json:"status"`
	Body   string `json:"body"`
}

// httpProxy holds pending proxy requests waiting for hub responses.
type httpProxy struct {
	mu      sync.Mutex
	pending map[string]chan httpProxyRes
	send    func(hubMsg) error
}

func newHTTPProxy(send func(hubMsg) error) *httpProxy {
	return &httpProxy{
		pending: make(map[string]chan httpProxyRes),
		send:    send,
	}
}

func (p *httpProxy) deliver(res httpProxyRes) {
	log.Printf("[bridge-proxy] deliver status=%d", res.Status)
	p.mu.Lock()
	ch, ok := p.pending[res.ReqID]
	if ok {
		delete(p.pending, res.ReqID)
	}
	p.mu.Unlock()
	if ok {
		ch <- res
	} else {
		log.Printf("[bridge-proxy] deliver dropped status=%d (no pending waiter)", res.Status)
	}
}

func (p *httpProxy) ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.send != nil
}

func (p *httpProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log.Printf("[bridge-proxy] incoming method=%q path=%q", r.Method, r.URL.Path)
	// Wait up to 30s for the bridge to connect to the hub
	for i := 0; i < 30; i++ {
		if p.ready() {
			break
		}
		time.Sleep(1 * time.Second)
	}
	if !p.ready() {
		log.Printf("[bridge-proxy] not ready method=%q path=%q status=%d", r.Method, r.URL.Path, http.StatusServiceUnavailable)
		http.Error(w, "bridge not connected to hub", http.StatusServiceUnavailable)
		return
	}
	reqID := fmt.Sprintf("%d", time.Now().UnixNano())
	var body string
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
	}
	headers := make(map[string]string)
	for k, v := range r.Header {
		if len(v) > 0 {
			headers[k] = v[0]
		}
	}
	req := httpProxyReq{
		ReqID:  reqID,
		Method: r.Method,
		Path:   r.URL.Path,
		Query:  r.URL.RawQuery,
		Body:   body,
		Header: headers,
	}
	ch := make(chan httpProxyRes, 1)
	p.mu.Lock()
	p.pending[reqID] = ch
	p.mu.Unlock()

	p.mu.Lock()
	sendFn := p.send
	p.mu.Unlock()
	if sendFn == nil {
		log.Printf("[bridge-proxy] sendFn nil method=%q path=%q status=%d", req.Method, req.Path, http.StatusServiceUnavailable)
		http.Error(w, "bridge not connected", http.StatusServiceUnavailable)
		return
	}
	log.Printf("[bridge-proxy] forwarding method=%q path=%q", req.Method, req.Path)
	if err := sendFn(hubMsg{Type: "http_proxy_req", Payload: mustJSON(req)}); err != nil {
		log.Printf("[bridge-proxy] send error method=%q path=%q status=%d", req.Method, req.Path, http.StatusBadGateway)
		p.mu.Lock()
		delete(p.pending, reqID)
		p.mu.Unlock()
		http.Error(w, "bridge send error", http.StatusBadGateway)
		return
	}

	select {
	case res := <-ch:
		log.Printf("[bridge-proxy] response method=%q path=%q status=%d", req.Method, req.Path, res.Status)
		w.WriteHeader(res.Status)
		_, _ = w.Write([]byte(res.Body))
	case <-time.After(10 * time.Second):
		log.Printf("[bridge-proxy] timeout method=%q path=%q status=%d", req.Method, req.Path, http.StatusGatewayTimeout)
		p.mu.Lock()
		delete(p.pending, reqID)
		p.mu.Unlock()
		http.Error(w, "hub proxy timeout", http.StatusGatewayTimeout)
	}
}

func printVersion() {
	fmt.Printf("claw-bridge %s (commit: %s, built: %s)\n", Version, Commit, BuildDate)
}

// daemonLockPath is a fixed literal: TMPDIR and HOME vary across exec shells
// in a sandbox, and a derived path would let a second daemon start.
const daemonLockPath = "/tmp/elasticclaw-claw-bridge.lock"

func main() {
	command, bootstrapFlag := classifyBridgeArgs(os.Args[1:])
	switch command {
	case "help":
		printBridgeUsage(os.Stdout)
		return
	case "invalid":
		printBridgeUsage(os.Stderr)
		os.Exit(2)
	case "version":
		printVersion()
		return
	case "linear":
		os.Exit(runLinearCLI(os.Args[2:]))
	case "control":
		os.Exit(runControlCLI(os.Args[2:]))
	}

	lock, err := acquireDaemonLock(daemonLockPath)
	if err != nil {
		log.Fatal(err)
	}
	if lock != nil {
		defer lock.Close()
	}

	// Retain restart history when an external supervisor relaunches this bridge.
	gatewayRestartBase = gatewayRestartBaseFromEnv()
	bootstrapMode := bootstrapFlag || os.Getenv("ELASTICCLAW_BOOTSTRAP") == "1"
	if bootstrapMode {
		if err := runBootstrap(); err != nil {
			log.Fatalf("[bootstrap] fatal: %v", err)
		}
	}

	hubURL := mustEnv("ELASTICCLAW_HUB_URL")
	clawID := mustEnv("ELASTICCLAW_CLAW_ID")
	token := mustEnv("ELASTICCLAW_CLAW_TOKEN")
	modelAuthToken := strings.TrimSpace(os.Getenv("ELASTICCLAW_MODEL_AUTH_TOKEN"))
	gatewayAddr := envOr("ELASTICCLAW_GATEWAY", "localhost:18789")
	clawName := envOr("ELASTICCLAW_CLAW_NAME", clawID)
	templateName := envOr("ELASTICCLAW_TEMPLATE", "")

	// Build independent conversation and workflow-control WebSocket URLs.
	wsBaseURL := strings.TrimRight(hubURL, "/")
	if strings.HasPrefix(wsBaseURL, "http://") {
		wsBaseURL = "ws://" + wsBaseURL[7:]
	} else if strings.HasPrefix(wsBaseURL, "https://") {
		wsBaseURL = "wss://" + wsBaseURL[8:]
	}
	wsURL := wsBaseURL + "/claw/ws"
	controlWSURL := wsBaseURL + "/claw/control/ws"
	log.Printf("  Mode:    direct")

	log.Printf("claw-bridge starting")
	log.Printf("  Hub:     %s", wsURL)
	log.Printf("  Claw ID: %s", clawID)
	log.Printf("  Gateway: %s", gatewayAddr)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Load gateway client config
	gwClient, err := loadGatewayClient(ctx, gatewayAddr)
	if err != nil {
		log.Fatalf("Failed to load gateway config: %v", err)
	}
	log.Printf("  Device:  %s", gwClient.device.DeviceID[:16]+"...")

	if checkGateway(gatewayAddr) {
		log.Printf("  ✓  gateway healthy at %s", gatewayAddr)
	} else {
		log.Printf("  ⚠️  gateway not responding at %s (will retry)", gatewayAddr)
	}

	// Start local HTTP proxy so tools in the sandbox can reach hub APIs
	// via http://localhost:18790 without needing a public hub URL.
	proxy := newHTTPProxy(nil) // send func wired up in runHubLoop
	queue := &msgQueue{}
	deduper := newMessageDeduper()
	// Acks produced before the first hub connection (startup re-apply) are
	// queued and replayed by runHubLoop.
	gwClient.onModelAck = sessionModelAckWriter(queue, nil)
	var control *controlSupervisor
	var controlHandler http.Handler = unavailableControlHandler{reason: "workflow v2 control is unavailable"}
	if controlPath, pathErr := defaultBridgeControlStorePath(); pathErr != nil {
		log.Printf("[control-v2] disabled: %v", pathErr)
	} else if controlStore, storeErr := openBridgeControlStore(controlPath); storeErr != nil {
		log.Printf("[control-v2] disabled: %v", storeErr)
	} else {
		defer controlStore.close()
		control = newControlSupervisor(ctx, controlWSURL, clawID, token, bridgeRegistration(true), controlStore)
		// Deferred after the store's close so tasks stop writing to it first.
		defer func() {
			if !control.close(controlShutdownGrace) {
				log.Printf("[control-v2] tasks still running after %s; closing store anyway", controlShutdownGrace)
			}
		}()
		controlHandler = control
	}
	protocolRegistration := bridgeRegistration(control != nil)
	localMux := http.NewServeMux()
	localMux.Handle(localControlPath, controlHandler)
	localMux.Handle("/", proxy)
	go func() {
		log.Printf("[bridge] local HTTP proxy on 127.0.0.1:18790")
		if err := http.ListenAndServe("127.0.0.1:18790", localMux); err != nil {
			log.Printf("[bridge] HTTP proxy error: %v", err)
		}
	}()

	// Establish the persistent gateway session before entering the hub loop.
	// Retry until we succeed (gateway may not be ready yet).
	var gwSession *gatewaySession
	for {
		if ctx.Err() != nil {
			return
		}
		if !checkGateway(gatewayAddr) {
			log.Printf("[bridge] waiting for gateway at %s...", gatewayAddr)
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
				continue
			}
		}
		gwSession, err = newGatewaySession(ctx, gwClient, gatewayReconnectTimeout)
		if err != nil {
			log.Printf("[bridge] failed to init gateway session: %v — retrying in 5s", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		break
	}
	log.Printf("[bridge] gateway session ready: %s", gwSession.getSessionKey())
	gwSession.branches = newBranchReporter(ctx, hubURL, clawID, token)
	setActiveGatewaySession(gwSession)
	if control != nil {
		control.setGatewaySession(gwSession)
	}

	// Start status channel goroutine (lightweight second WS to hub)
	go runStatusChannel(ctx, wsURL, clawID, clawName, templateName, token)

	for {
		if err := runHubLoop(ctx, wsURL, clawID, clawName, templateName, token, modelAuthToken,
			protocolRegistration, control, gwClient, gwSession, proxy, queue, deduper); err != nil {
			if ctx.Err() != nil {
				log.Printf("shutting down")
				return
			}
			log.Printf("[bridge] disconnected from hub: %v", err)
			if !checkGateway(gatewayAddr) {
				log.Printf("[bridge] ⚠️  openclaw gateway not responding at %s", gatewayAddr)
			}
			log.Printf("[bridge] reconnecting in 5s...")
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
	}
}

// runStatusChannel maintains a lightweight second WebSocket to the hub for
// watchdog / health pings. It replies to status_ping with status_pong.
func runStatusChannel(ctx context.Context, wsURL, clawID, clawName, templateName, token string) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{
				"User-Agent":                 {"claw-bridge/1.0"},
				"ngrok-skip-browser-warning": {"true"},
			},
		})
		if err != nil {
			log.Printf("[status] dial failed: %v — retry in %v", err, backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = time.Second
		conn.SetReadLimit(1 << 20) // 1MB

		reg := hubMsg{
			Type: "register",
			Payload: mustJSON(map[string]interface{}{
				"claw_id":  clawID,
				"name":     clawName,
				"template": templateName,
				"token":    token,
				"channel":  "status",
			}),
		}
		if err := wsjson.Write(ctx, conn, reg); err != nil {
			conn.CloseNow()
			log.Printf("[status] register failed: %v — retry", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}

		var ack hubMsg
		if err := wsjson.Read(ctx, conn, &ack); err != nil || ack.Type != "registered" {
			conn.CloseNow()
			log.Printf("[status] register ack failed: %v — retry", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		log.Printf("[status] connected")

		// Start a background goroutine to send WebSocket ping frames every 30s.
		// This keeps the connection alive at the TCP/WebSocket layer, preventing
		// proxies and the nhooyr/websocket library from dropping the idle connection.
		pingCtx, pingCancel := context.WithCancel(ctx)
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-pingCtx.Done():
					return
				case <-ticker.C:
					pingDeadlineCtx, pingDeadlineCancel := context.WithTimeout(pingCtx, 10*time.Second)
					err := conn.Ping(pingDeadlineCtx)
					pingDeadlineCancel()
					if err != nil {
						log.Printf("[status] ping failed: %v", err)
						// Tear the connection down so the read loop unblocks and
						// reconnects; a pong timeout does not close the conn itself.
						conn.CloseNow()
						return
					}
				}
			}
		}()

		// Read loop — reply to pings
		for {
			var msg hubMsg
			if err := wsjson.Read(ctx, conn, &msg); err != nil {
				log.Printf("[status] read error: %v — reconnecting", err)
				break
			}
			if msg.Type == "status_ping" {
				_ = wsjson.Write(ctx, conn, hubMsg{Type: "status_pong"})
			}
			if msg.Type == "nudge" {
				var p struct {
					Content string `json:"content"`
				}
				if err := json.Unmarshal(msg.Payload, &p); err == nil && p.Content != "" {
					go injectGatewayNudge(ctx, p.Content)
				}
			}
		}
		pingCancel() // stop the ping goroutine before closing the connection
		conn.CloseNow()
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func runHubLoop(ctx context.Context, wsURL, clawID, clawName, templateName, token, modelAuthToken string,
	protocolRegistration bridgeProtocolRegistration, control *controlSupervisor, gwClient *gatewayClient,
	gwSession *gatewaySession, proxy *httpProxy, queue *msgQueue, deduper *messageDeduper) error {
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"User-Agent":                 {"claw-bridge/1.0"},
			"ngrok-skip-browser-warning": {"true"},
		},
	})
	if err != nil {
		return fmt.Errorf("dial hub: %w", err)
	}
	conn.SetReadLimit(32 * 1024 * 1024) // 32MB
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()
	defer conn.CloseNow()
	writeHub := func(msg hubMsg) error {
		return writeHubMessage(connCtx, conn, msg)
	}

	// Register with the hub — gateway_ready=false until session is established
	reg := hubMsg{
		Type: "register",
		Payload: mustJSON(map[string]interface{}{
			"claw_id":          clawID,
			"name":             clawName,
			"template":         templateName,
			"token":            token,
			"model_auth_token": modelAuthToken,
			"gateway_ready":    gwSession.IsReady(),
			"bridge_version":   protocolRegistration.BridgeVersion,
			"protocols":        protocolRegistration.Protocols,
			"capabilities":     protocolRegistration.Capabilities,
		}),
	}
	if err := writeHub(reg); err != nil {
		return fmt.Errorf("register: %w", err)
	}

	// Expect registered ack
	var ack hubMsg
	if err := wsjson.Read(ctx, conn, &ack); err != nil {
		return fmt.Errorf("read ack: %w", err)
	}
	if ack.Type != "registered" {
		return fmt.Errorf("expected registered, got %s", ack.Type)
	}
	var registered struct {
		ModelAuthCredential *managedModelAuthCredential `json:"model_auth_credential"`
		ModelAuthError      string                      `json:"model_auth_error"`
		WorkflowControl     *workflowControlBinding     `json:"workflow_control"`
	}
	if len(ack.Payload) > 0 && string(ack.Payload) != "null" {
		if err := json.Unmarshal(ack.Payload, &registered); err != nil {
			return fmt.Errorf("parse registered payload: %w", err)
		}
	}
	var lastModelAuthSync atomic.Int64
	if registered.ModelAuthCredential != nil {
		if err := applyManagedGrokOAuthCredential(*registered.ModelAuthCredential); err != nil {
			return fmt.Errorf("apply registered model credential: %w", err)
		}
		lastModelAuthSync.Store(time.Now().UnixNano())
	} else if registered.ModelAuthError != "" {
		log.Printf("[model-auth] %s", registered.ModelAuthError)
	}
	if control != nil {
		control.updateBinding(registered.WorkflowControl)
	}
	log.Printf("registered with hub as %s", clawID)

	writeActivity := func() func(agentActivity) {
		var (
			lastPayload []byte
			mu          sync.Mutex
		)
		return func(activity agentActivity) {
			cleaned := cleanAgentActivity(activity)
			payload := mustJSON(cleaned)
			mu.Lock()
			defer mu.Unlock()
			if bytes.Equal(payload, lastPayload) {
				return
			}
			if err := writeHub(hubMsg{
				Type:    "agent_activity",
				Payload: payload,
			}); err != nil {
				return
			}
			lastPayload = payload
		}
	}()
	if control != nil {
		control.setActivitySink(writeActivity)
		// Reconnects run sequentially, so clearing on exit never drops the
		// next connection's sink; task activity is skipped while disconnected.
		defer control.setActivitySink(nil)
	}

	// Replay any queued entries that accumulated while we were disconnected.
	// Completed replies/notices are delivered directly; only unprocessed inputs
	// re-run an agent turn.
	deliver := func(role, content string) error {
		return writeHub(hubMsg{
			Type:    "message",
			Payload: mustJSON(map[string]interface{}{"role": role, "content": content}),
		})
	}
	runTurn := func(messageID, content string) {
		queue.activeTurns.Add(1)
		go func(c string) {
			defer queue.activeTurns.Add(-1)
			agentCtx, agentCancel := context.WithTimeout(context.Background(), agentTurnTimeout)
			defer agentCancel()
			reply, agentErr := gwSession.SendMessage(agentCtx, c, messageID, func(chunk string) {
				_ = writeHub(hubMsg{
					Type:    "chunk",
					Payload: mustJSON(map[string]interface{}{"role": "claw", "content": chunk}),
				})
			}, func(activity agentActivity) {
				writeActivity(activity)
			})
			if agentErr != nil {
				if !reportSessionRecovery(agentErr, messageID, &reply, gwSession, writeActivity, writeHub, queue) {
					reply = fmt.Sprintf("%s %v", types.BridgeReplayErrorPrefix, agentErr)
				}
			}
			if writeErr := deliver("claw", reply); writeErr != nil {
				// Hub connection dropped — queue the completed reply, not the input,
				// so the turn is not re-run (avoids duplicating side effects).
				log.Printf("[bridge] hub write failed, queuing completed reply for redelivery: %v", writeErr)
				queue.pushReply(reply)
			}
		}(content)
	}
	// Install the live ack writer before replaying, so an ack produced during
	// the replay is not parked in the queue until the next reconnect.
	gwSession.setOnModelAck(sessionModelAckWriter(queue, writeHub))
	replayQueued(queue, deliver, writeHub, runTurn)

	// Wire up the HTTP proxy send function for this connection
	proxy.mu.Lock()
	proxy.send = func(msg hubMsg) error {
		return writeHub(msg)
	}
	proxy.mu.Unlock()

	// Capture this connection's writer. If this hub connection has died by the
	// time a gateway reconnect replaces the session, the callback queues the
	// edge for replay instead of writing through a newer connection implicitly.
	gwSession.setOnSessionReplaced(func(previousKey, interruptedMessageID string) {
		activityMessage := "OpenClaw session was replaced after gateway reconnect; waiting for the hub to resume the task (reason=gateway_reconnect)"
		writeActivity(agentActivity{Kind: "session_rotated", Message: activityMessage})
		recovery := buildSessionRecoveryEdge(gwSession, &sessionRotatedError{reason: types.SessionLossReasonGatewayReconnect, previousKey: previousKey}, "rotated")
		recovery.InterruptedMessageID = interruptedMessageID
		keyPayload, _ := json.Marshal(recovery)
		edge := hubMsg{Type: "session_rotated", Payload: keyPayload}
		if err := writeHub(edge); err != nil {
			log.Printf("[bridge] session replacement edge write failed, queuing for replay: %v", err)
			queue.pushControl(edge)
		}
	})

	// Heartbeats run on a single goroutine (the ticker in startHubKeepalives),
	// so this needs no lock. It quiets the sessions.list failure log after the
	// first miss: an older gateway without the method would otherwise fail
	// every 15s forever.
	subagentPollFailLogged := false
	startHubKeepalives(connCtx, func(pingCtx context.Context) error {
		pingCtx, cancel := context.WithTimeout(pingCtx, 10*time.Second)
		defer cancel()
		return conn.Ping(pingCtx)
	}, func() {
		// A failed ping means the connection is dead or half-open. The websocket
		// library does not close the conn on a pong timeout, so tear it down
		// explicitly to unblock the main read loop and trigger reconnection.
		connCancel()
		conn.CloseNow()
	}, func() {
		lastSyncUnixNano := lastModelAuthSync.Load()
		if strings.TrimSpace(os.Getenv("ELASTICCLAW_MODEL_AUTH_PROVIDER")) == "grok" &&
			(lastSyncUnixNano == 0 || time.Since(time.Unix(0, lastSyncUnixNano)) >= managedGrokAuthSyncInterval) {
			if err := writeHub(hubMsg{Type: "model_auth_sync"}); err == nil {
				lastModelAuthSync.Store(time.Now().UnixNano())
			}
		}
		go gwSession.refreshContextUsage(connCtx)
		health := !gatewayProcessExited() && checkGateway(gwClient.addr)
		cu := gwSession.ContextUsage()
		usage := gwSession.Usage()
		restarts := gatewayRestartBase + gatewayRestartCount()
		// Best-effort subagent activity: subagentHeartbeatFields returns both
		// fields only for a successful poll, so on any failure (RPC error,
		// method not found on an older gateway, unparseable payload) the hub
		// falls back to judging idleness without them, rather than being fed
		// a fabricated "nothing running".
		subagentFields, subagentLog := subagentHeartbeatFields(gwSession.IsReady(), func() (int, error) {
			return gwSession.pollSubagentActivity(connCtx)
		}, &subagentPollFailLogged)
		log.Printf("[heartbeat] sending: gateway_healthy=%v gateway_ready=%v context_usage=%d%% restart_count=%d%s", health, gwSession.IsReady(), cu, restarts, subagentLog)
		heartbeatPayload := map[string]interface{}{"gateway_healthy": health, "gateway_ready": gwSession.IsReady(), "context_usage": cu, "restart_count": restarts}
		queue.addTurnHeartbeat(heartbeatPayload)
		for k, v := range subagentFields {
			heartbeatPayload[k] = v
		}
		addHeartbeatSessionKeys(heartbeatPayload, usage.sessionKey, gwSession.getSessionKey())
		if usage.inputTokens != nil {
			heartbeatPayload["input_tokens"] = usage.inputTokens
		}
		if usage.outputTokens != nil {
			heartbeatPayload["output_tokens"] = usage.outputTokens
		}
		if usage.totalTokens != nil {
			heartbeatPayload["total_tokens"] = usage.totalTokens
		}
		if usage.estimatedCostUSD != nil {
			heartbeatPayload["estimated_cost_usd"] = usage.estimatedCostUSD
		}
		if usage.model != "" {
			heartbeatPayload["model"] = usage.model
		}
		if usage.modelProvider != "" {
			heartbeatPayload["model_provider"] = usage.modelProvider
		}
		if usage.cacheReadTokens != nil {
			heartbeatPayload["cache_read_tokens"] = usage.cacheReadTokens
		}
		if usage.cacheWriteTokens != nil {
			heartbeatPayload["cache_write_tokens"] = usage.cacheWriteTokens
		}
		_ = writeHub(hubMsg{Type: "heartbeat", Payload: mustJSON(heartbeatPayload)})
	})

	// Main read loop
	for {
		var msg hubMsg
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			return fmt.Errorf("read: %w", err)
		}

		log.Printf("recv type=%s", msg.Type)
		switch msg.Type {
		case "message":
			var m map[string]interface{}
			if err := json.Unmarshal(msg.Payload, &m); err != nil {
				log.Printf("payload unmarshal error: %v", err)
				continue
			}
			content, _ := m["content"].(string)
			if content == "" {
				continue
			}
			id, _ := m["id"].(string)
			if id == "" {
				log.Printf("[bridge] warning: message without id, dedup disabled for it")
			}
			if deduper.seen(id) {
				log.Printf("[bridge] skipping duplicate message id=%s", id)
				continue
			}
			// Captured on the read loop: switches read before this message
			// apply first, later ones do not delay it.
			switchBarrier := gwSession.switchBarrier()
			queue.activeTurns.Add(1)
			go func() {
				defer queue.activeTurns.Add(-1)
				select {
				case <-switchBarrier:
				case <-ctx.Done():
					return
				}
				if !gwSession.IsReady() {
					log.Printf("[bridge] gateway not ready, queuing message for later")
					queue.pushInput(id, content)
					return
				}

				agentCtx, agentCancel := context.WithTimeout(context.Background(), agentTurnTimeout)
				defer agentCancel()

				log.Printf("[bridge] → openclaw: %q", content[:min(len(content), 80)])

				reply, agentErr := gwSession.SendMessage(agentCtx, content, id, func(chunk string) {
					_ = writeHub(hubMsg{
						Type: "chunk",
						Payload: mustJSON(map[string]interface{}{
							"role":    "claw",
							"content": chunk,
						}),
					})
				}, func(activity agentActivity) {
					writeActivity(activity)
				})
				if agentErr != nil {
					log.Printf("[bridge] ✗ agent error: %v", agentErr)
					if !reportSessionRecovery(agentErr, id, &reply, gwSession, writeActivity, writeHub, queue) {
						reply = fmt.Sprintf("%s %v", types.BridgeErrorPrefix, agentErr)
					}
				} else {
					log.Printf("[bridge] ← openclaw: %q", reply[:min(len(reply), 120)])
				}

				if writeErr := deliver("claw", reply); writeErr != nil {
					// Hub connection dropped — queue the completed reply for redelivery,
					// not the input, so the turn is not re-run on reconnect.
					log.Printf("[bridge] hub write failed, queuing completed reply for redelivery: %v", writeErr)
					queue.pushReply(reply)
				}
			}()

		case "session_model":
			var p types.SessionModelPayload
			if err := json.Unmarshal(msg.Payload, &p); err != nil {
				log.Printf("[session-model] invalid payload: %v", err)
				continue
			}
			// The read loop only chains channels; the switch runs after the
			// previous one so the gateway sees patches in arrival order.
			prev, done := gwSession.installSwitchBarrier()
			// The deadline starts at read time so a switch queued behind a slow
			// one still answers before the hub stops waiting.
			switchCtx, switchCancel := context.WithTimeout(ctx, sessionModelDeadline)
			go func() {
				defer switchCancel()
				defer close(done)
				select {
				case <-prev:
				case <-ctx.Done():
					return
				}
				ack := gwSession.handleSessionModel(switchCtx, p)
				if err := writeHub(hubMsg{Type: "session_model_ack", Payload: mustJSON(ack)}); err != nil {
					log.Printf("[session-model] ack write failed: %v", err)
				}
			}()

		case "model_auth_credential":
			var credential managedModelAuthCredential
			if err := json.Unmarshal(msg.Payload, &credential); err != nil {
				log.Printf("[model-auth] invalid managed credential: %v", err)
			} else if err := applyManagedGrokOAuthCredential(credential); err != nil {
				log.Printf("[model-auth] apply managed credential: %v", err)
			} else {
				lastModelAuthSync.Store(time.Now().UnixNano())
			}

		case "http_proxy_res":
			var res httpProxyRes
			if err := json.Unmarshal(msg.Payload, &res); err == nil {
				proxy.deliver(res)
			}

		case "file":
			go handleFileMessage(connCtx, conn, msg.Payload)

		case "file_read":
			go handleFileReadMessage(connCtx, conn, msg.Payload)

		case "checkpoint_create":
			// Intentionally uses the signal ctx, not connCtx: the handler reports
			// back over HTTP (never writes to conn), and an in-progress checkpoint
			// upload must survive hub reconnects.
			go handleCheckpointCreate(ctx, msg.Payload)

		case "volume_attach":
			go handleVolumeAttach(connCtx, conn, msg.Payload)

		case "volume_sync":
			go handleVolumeSync(connCtx, conn, msg.Payload)

		default:
			// ignore unknown message types
		}
	}
}

// addHeartbeatSessionKeys keeps the usage snapshot and the live gateway
// identity separate. The hub uses only gateway_session_key for session-loss
// detection, since sessions.describe may be stale while a gateway recovers.
func addHeartbeatSessionKeys(payload map[string]interface{}, snapshotKey, gatewayKey string) {
	if snapshotKey != "" {
		payload["session_key"] = snapshotKey
	}
	if gatewayKey != "" {
		payload["gateway_session_key"] = gatewayKey
	}
}

func checkGateway(addr string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s/healthz", addr), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("required env var %s is not set", key)
	}
	return v
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func mustJSON(v interface{}) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
