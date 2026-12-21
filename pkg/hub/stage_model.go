package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"nhooyr.io/websocket/wsjson"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// Per-stage session models (Stage B, AIEDEV-29): the hub switches the claw's
// OpenClaw session model on stage entry with session_model / session_model_ack
// on the conversation WebSocket, and turns every unusable result into a
// fallback to the default model.

// sessionModelWait bounds the wait for one session_model_ack. A variable so
// tests can shorten it.
var sessionModelWait = 30 * time.Second

var (
	// errSessionModelTimeout: no ack within sessionModelWait, or ctx ended
	// during the wait.
	errSessionModelTimeout = errors.New("session model ack timed out")
	// errClawNotConnected: no connection at call time.
	errClawNotConnected = errors.New("claw not connected")
	// errClawDisconnected: the connection closed during the wait, or the
	// frame could not be written.
	errClawDisconnected = errors.New("claw disconnected")
)

// addSessionModelWaiter registers the waiter for requestID before its frame
// is written, so an ack can never arrive first.
func (s *Server) addSessionModelWaiter(requestID string) chan types.SessionModelAck {
	ch := make(chan types.SessionModelAck, 1)
	s.fileAckMu.Lock()
	if s.sessionModelWaiters == nil {
		s.sessionModelWaiters = make(map[string]chan types.SessionModelAck)
	}
	s.sessionModelWaiters[requestID] = ch
	s.fileAckMu.Unlock()
	return ch
}

func (s *Server) removeSessionModelWaiter(requestID string) {
	s.fileAckMu.Lock()
	delete(s.sessionModelWaiters, requestID)
	s.fileAckMu.Unlock()
}

// writeSessionModelFrame writes one session_model frame on cc's connection.
func writeSessionModelFrame(ctx context.Context, cc *clawConn, p types.SessionModelPayload) error {
	select {
	case <-cc.closed:
		return errClawDisconnected
	default:
	}
	if err := wsjson.Write(ctx, cc.conn, types.WSMessage{Type: "session_model", Payload: p}); err != nil {
		if ctx.Err() != nil {
			return errSessionModelTimeout
		}
		return errClawDisconnected
	}
	return nil
}

// awaitSessionModelAck waits for the ack on ch for at most wait, ctx, or the
// connection closing. An ack the read loop delivered before closing wins.
func awaitSessionModelAck(ctx context.Context, cc *clawConn, ch chan types.SessionModelAck, wait time.Duration) (types.SessionModelAck, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case ack := <-ch:
		return ack, nil
	case <-cc.closed:
		select {
		case ack := <-ch:
			return ack, nil
		default:
		}
		return types.SessionModelAck{}, errClawDisconnected
	case <-ctx.Done():
		return types.SessionModelAck{}, errSessionModelTimeout
	case <-timer.C:
		return types.SessionModelAck{}, errSessionModelTimeout
	}
}

// dispatchSessionModel writes a session_model frame and waits for its ack
// (sessionModelWait, ctx, or the connection closing). It blocks, so it must
// never run on a claw read loop or in the register handler (NFR7): acks are
// read by that loop.
func (s *Server) dispatchSessionModel(ctx context.Context, cc *clawConn, p types.SessionModelPayload) (types.SessionModelAck, error) {
	return s.dispatchSessionModelWithin(ctx, cc, p, sessionModelWait)
}

func (s *Server) dispatchSessionModelWithin(ctx context.Context, cc *clawConn, p types.SessionModelPayload, wait time.Duration) (types.SessionModelAck, error) {
	if cc == nil || cc.conn == nil {
		return types.SessionModelAck{}, errClawNotConnected
	}
	if p.RequestID == "" {
		p.RequestID = uuid.NewString()
	}
	ch := s.addSessionModelWaiter(p.RequestID)
	defer s.removeSessionModelWaiter(p.RequestID)
	if err := writeSessionModelFrame(ctx, cc, p); err != nil {
		return types.SessionModelAck{}, err
	}
	return awaitSessionModelAck(ctx, cc, ch, wait)
}

// sendSessionModelAsync writes the frame synchronously on the caller's
// goroutine, so a later write on the same socket reaches the bridge after it,
// and hands the ack (or the wait error) to onAck in a goroutine. It returns
// the write error; onAck is not called when the write fails.
func (s *Server) sendSessionModelAsync(cc *clawConn, p types.SessionModelPayload, onAck func(types.SessionModelAck, error)) error {
	if cc == nil || cc.conn == nil {
		return errClawNotConnected
	}
	if p.RequestID == "" {
		p.RequestID = uuid.NewString()
	}
	ch := s.addSessionModelWaiter(p.RequestID)
	writeCtx, cancel := context.WithTimeout(context.Background(), sessionModelWait)
	err := writeSessionModelFrame(writeCtx, cc, p)
	cancel()
	if err != nil {
		s.removeSessionModelWaiter(p.RequestID)
		return err
	}
	s.safeGo("session model ack", func() {
		defer s.removeSessionModelWaiter(p.RequestID)
		ack, err := awaitSessionModelAck(context.Background(), cc, ch, sessionModelWait)
		if onAck != nil {
			onAck(ack, err)
		}
	})
	return nil
}

// routeSessionModelAck runs on the claw read loop and never blocks: request
// acks go to their waiter; reapply/turn reports are handled in safeGo, at
// most one per claw at a time (a report arriving meanwhile replaces the
// pending one and runs next); any other source is ignored.
func (s *Server) routeSessionModelAck(cc *clawConn, ack types.SessionModelAck) {
	switch ack.Source {
	case types.SessionModelSourceReapply, types.SessionModelSourceTurn:
		var handle func()
		switch {
		case ack.FellBack || (ack.Source == types.SessionModelSourceTurn && !ack.OK):
			handle = func() { s.recordBridgeFallback(cc, ack, ack.Source) }
		case ack.Source == types.SessionModelSourceReapply && ack.OK:
			handle = func() { s.recordBridgeReapply(cc, ack) }
		default:
			return
		}
		s.queueStageModelReport(cc.id, handle)
	case types.SessionModelSourceRequest:
		if ack.RequestID == "" {
			return
		}
		s.fileAckMu.Lock()
		ch := s.sessionModelWaiters[ack.RequestID]
		delete(s.sessionModelWaiters, ack.RequestID)
		s.fileAckMu.Unlock()
		if ch == nil {
			s.logStageModelOncePerMinute("unknown-ack/"+cc.id, "claw %s: ack for an unknown session_model request dropped", cc.id)
			return
		}
		select {
		case ch <- ack:
		default:
		}
	}
}

// stageModelReportSlot is the in-flight bridge report handler of one claw
// (stageModelReportsInFlight) and the latest report waiting behind it.
type stageModelReportSlot struct {
	mu   sync.Mutex
	next func()
	done bool // the handler goroutine is exiting; the slot no longer accepts reports
}

// queueStageModelReport runs handle in a goroutine, or, when a report of the
// claw is already being handled, keeps it as the next one (replacing an
// older pending report: every handler re-checks the hub's current intent).
// It never blocks.
func (s *Server) queueStageModelReport(clawID string, handle func()) {
	for {
		slot := &stageModelReportSlot{}
		v, busy := s.stageModelReportsInFlight.LoadOrStore(clawID, slot)
		if !busy {
			s.safeGo("session model report", func() { s.drainStageModelReports(clawID, slot, handle) })
			return
		}
		cur := v.(*stageModelReportSlot)
		cur.mu.Lock()
		accepted := !cur.done
		if accepted {
			cur.next = handle
		}
		cur.mu.Unlock()
		if accepted {
			return
		}
	}
}

// drainStageModelReports handles handle, then every report queued behind it,
// and releases the claw's slot (also when a handler panics).
func (s *Server) drainStageModelReports(clawID string, slot *stageModelReportSlot, handle func()) {
	release := func() {
		slot.done, slot.next = true, nil
		s.stageModelReportsInFlight.CompareAndDelete(clawID, slot)
	}
	finished := false
	defer func() {
		if !finished {
			slot.mu.Lock()
			release()
			slot.mu.Unlock()
		}
	}()
	for {
		handle()
		slot.mu.Lock()
		handle, slot.next = slot.next, nil
		if handle == nil {
			release()
			finished = true
			slot.mu.Unlock()
			return
		}
		slot.mu.Unlock()
	}
}

// stageModelDefault is the stored form of "reset to agents.defaults.model"
// in claws.desired_model / applied_model (the wire form is model:null).
const stageModelDefault = "default"

// model_selected statuses (02 §12.1).
const (
	stageModelStatusApplied     = "applied"
	stageModelStatusPending     = "pending"
	stageModelStatusUnchanged   = "unchanged"
	stageModelStatusSuperseded  = "superseded"
	stageModelStatusDeferred    = "deferred"
	stageModelStatusUnconfirmed = "unconfirmed"
	stageModelStatusFallback    = "fallback"
	stageModelStatusResent      = "resent"
	stageModelStatusReapplied   = "reapplied"
)

// Fallback reasons: the closed set of P6 triggers (02 §4.4), plus
// lock_timeout, the reason of status unconfirmed (never a fallback).
const (
	stageModelReasonInvalidModel          = "invalid_model"
	stageModelReasonProviderNotInClaw     = "provider_not_in_claw"
	stageModelReasonNoKey                 = "no_key"
	stageModelReasonProviderNotRegistered = "provider_not_registered"
	stageModelReasonNotSeeded             = "not_seeded"
	stageModelReasonProviderLimited       = "provider_limited"
	stageModelReasonBridgeLacksCapability = "bridge_lacks_capability"
	stageModelReasonPatchRejected         = types.SessionModelErrorPatchRejected
	stageModelReasonTimeout               = "timeout"
	stageModelReasonStaleGeneration       = "stale_generation"
	stageModelReasonClawUnreachable       = "claw_unreachable"
	stageModelReasonBridgeReported        = "bridge_reported"
	stageModelReasonLockTimeout           = "lock_timeout"
)

// stageModelRequest asks for the session model of one stage (v1) or state (v2).
type stageModelRequest struct {
	ClawID, StageID string
	Model           string // "" = reset to the default model (P5)
	RunID           string // v2 only: superseded check against the run's current state
	WaitReset       bool   // v2 only: a fallback reset waits for its ack (fallbackToDefault Wait)
	// Attempt is the v2 effect attempt count; a deferred event is recorded
	// only when it is at most 1 (v1 leaves it 0).
	Attempt int
}

// clawModelSnapshot is everything planStageSwitch decides on, read once
// under the per-claw lock.
type clawModelSnapshot struct {
	DesiredModel             string
	StageModels              []string                     // claws.stage_models (non-nil: feature on)
	Providers                []string                     // clawLLMProviders
	InitialProvider          string                       // provider of the claw's resolved initial key (A-D9)
	KeyStatus                map[string]providerKeyStatus // providerKey per provider
	Registered               map[string]bool              // InitialProvider plus extraLLMProviders
	LimitedProviders         map[string]bool              // active, unexpired limit record on the provider's key identity
	Connected, HasCapability bool                         // cc != nil, cc advertised session.model
}

type planKind int

const (
	planSend planKind = iota
	planNoop
	planFallback
)

type switchPlan struct {
	Kind   planKind
	Target string // "default" or the exact OpenClaw model id to send
	Reason string // fallback reason iff Kind == planFallback
}

// planStageSwitch decides what one stage entry does; pure, first match wins
// (02 §4.2). It is the single place the wire id is computed: a later
// API-key provider maps its id onto Target here.
func planStageSwitch(req stageModelRequest, snap clawModelSnapshot) switchPlan {
	fallback := func(reason string) switchPlan { return switchPlan{Kind: planFallback, Reason: reason} }
	if req.Model == "" {
		if snap.Connected && !snap.HasCapability {
			if snap.DesiredModel == "" || snap.DesiredModel == stageModelDefault {
				return switchPlan{Kind: planNoop}
			}
			return fallback(stageModelReasonBridgeLacksCapability)
		}
		return switchPlan{Kind: planSend, Target: stageModelDefault}
	}
	provider, err := types.ParseStageModel(req.Model)
	if err != nil || req.Model != strings.TrimSpace(req.Model) {
		return fallback(stageModelReasonInvalidModel)
	}
	if !slices.Contains(snap.Providers, provider) {
		return fallback(stageModelReasonProviderNotInClaw)
	}
	if provider != snap.InitialProvider {
		if status, ok := snap.KeyStatus[provider]; !ok || status != providerKeyOK {
			return fallback(stageModelReasonNoKey)
		}
	}
	if !snap.Registered[provider] {
		return fallback(stageModelReasonProviderNotRegistered)
	}
	if !slices.Contains(snap.StageModels, req.Model) {
		return fallback(stageModelReasonNotSeeded)
	}
	if snap.LimitedProviders[provider] {
		return fallback(stageModelReasonProviderLimited)
	}
	if snap.Connected && !snap.HasCapability {
		return fallback(stageModelReasonBridgeLacksCapability)
	}
	return switchPlan{Kind: planSend, Target: req.Model}
}

// clawModelRow is the claws row the session model paths read.
type clawModelRow struct {
	DesiredModel, AppliedModel string
	Generation                 int64
	LLMKey, DefaultModel       string
	RawProviders               sql.NullString
}

func (s *Server) loadClawModelRow(clawID string) (clawModelRow, error) {
	var row clawModelRow
	err := s.db.QueryRow(`SELECT desired_model, desired_model_generation, applied_model,
		COALESCE(llm_key,''), COALESCE(default_model,''), llm_providers FROM claws WHERE id=?`, clawID).Scan(
		&row.DesiredModel, &row.Generation, &row.AppliedModel,
		&row.LLMKey, &row.DefaultModel, &row.RawProviders)
	return row, err
}

func (s *Server) hubConfigSnapshot() *types.HubConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hubCfg
}

func (s *Server) liveClawConn(clawID string) *clawConn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.claws[clawID]
}

// loadClawModelSnapshot reads the planner's inputs. The short s.mu / cc
// reads are released before it returns.
func (s *Server) loadClawModelSnapshot(clawID string, row clawModelRow) clawModelSnapshot {
	cfg := s.hubConfigSnapshot()
	var keys []*types.LLMKeyConfig
	if cfg != nil {
		keys = cfg.LLMKeys
	}
	providers := clawLLMProvidersFromRow(cfg, clawID, row.RawProviders, row.LLMKey, row.DefaultModel)
	initial := resolveActiveProvider(keys, row.LLMKey)
	snap := clawModelSnapshot{
		DesiredModel:     row.DesiredModel,
		StageModels:      loadClawStageModelsRaw(s.db, clawID),
		Providers:        providers,
		InitialProvider:  initial,
		KeyStatus:        make(map[string]providerKeyStatus, len(providers)),
		Registered:       map[string]bool{},
		LimitedProviders: map[string]bool{},
	}
	if initial != "" {
		snap.Registered[initial] = true
	}
	for _, p := range extraLLMProviders(keys, row.LLMKey, providers, initial) {
		snap.Registered[p] = true
	}
	for _, p := range providers {
		_, snap.KeyStatus[p] = providerKey(keys, row.LLMKey, p)
	}
	if records := s.llmUsageLimitRecords(); len(records) > 0 {
		nowAt := time.Now()
		for _, p := range providers {
			identity, ok := clawProviderKeyIdentity(cfg, row.LLMKey, providers, p)
			if !ok {
				continue
			}
			for _, record := range records {
				if record.Active() && (record.RetryAt.IsZero() || record.RetryAt.After(nowAt)) &&
					llmLimitKeyMatches(cfg, record.KeyID, identity) {
					snap.LimitedProviders[p] = true
					break
				}
			}
		}
	}
	cc := s.liveClawConn(clawID)
	snap.Connected = cc != nil
	snap.HasCapability = cc.hasCapability(types.CapabilitySessionModel)
	return snap
}

// stageModelGenerationHorizon bounds a bridge-reported generation the hub
// adopts: a stale ack further ahead of the hub clock is corrupt or forged.
const stageModelGenerationHorizon = 24 * time.Hour

// nextStageModelGeneration returns the generation for a new desired_model
// write: max(nowNS, stored+1), and above bridge (a stale ack's persisted
// generation, 0 = none) unless bridge is more than 24 h ahead of nowNS.
func nextStageModelGeneration(nowNS, stored, bridge int64) int64 {
	gen := max(nowNS, stored+1)
	if bridge > 0 && bridge <= nowNS+int64(stageModelGenerationHorizon) {
		gen = max(gen, bridge+1)
	}
	return gen
}

const taskRunEventModelSelected = "model_selected"

// model_selected origins.
const (
	stageModelOriginStage    = "stage"
	stageModelOriginRegister = "register"
	stageModelOriginReapply  = "reapply"
	stageModelOriginTurn     = "turn"
)

// stageModelErrorMaxRunes bounds gateway text stored in events.
const stageModelErrorMaxRunes = 300

// modelSelectedEvent is the canonical model_selected detail (02 §12.1).
// Model fields hold hub-stored forms; "" is shown as "default".
type modelSelectedEvent struct {
	Origin, StageID                        string
	Requested, Previous, Applied, Resolved string
	Generation                             int64
	Status, FallbackReason                 string
	ErrorClass, Error, BridgeModel         string
}

func displayStageModel(model string) string {
	if model == "" {
		return stageModelDefault
	}
	return model
}

// recordModelSelected writes one model_selected event for the claw's task
// run (none for claws without one). Optional keys are omitted when empty.
func (s *Server) recordModelSelected(clawID string, ev modelSelectedEvent) {
	detail := map[string]any{
		"origin":          ev.Origin,
		"stage_id":        ev.StageID,
		"requested_model": displayStageModel(ev.Requested),
		"previous_model":  displayStageModel(ev.Previous),
		"applied_model":   displayStageModel(ev.Applied),
		"generation":      ev.Generation,
		"status":          ev.Status,
		"fallback_reason": ev.FallbackReason,
		"error":           ev.Error,
	}
	if ev.Resolved != "" {
		detail["resolved_model"] = ev.Resolved
	}
	if ev.ErrorClass != "" {
		detail["error_class"] = ev.ErrorClass
	}
	if ev.BridgeModel != "" {
		detail["bridge_model"] = ev.BridgeModel
	}
	if err := s.recordTaskRunEventForClaw(clawID, TaskRunEvent{
		EventKey:        taskRunEventModelSelected + ":" + ev.Origin + ":" + sanitizeTaskRunEventKey(ev.StageID) + ":" + uuid.NewString(),
		Source:          taskRunSourceHub,
		EventType:       taskRunEventModelSelected,
		ActorType:       taskRunActorSystem,
		InteractionRole: taskRunInteractionNeutral,
		Detail:          detail,
		OccurredAt:      now(),
	}); err != nil {
		log.Printf("[stage-model] record %s event for claw %s: %v", ev.Status, shortID(clawID), err)
	}
}

// stageModelErrorInputMaxRunes bounds the VM-supplied text masked for one
// event, so an oversized ack error costs bounded work.
const stageModelErrorInputMaxRunes = 4096

// stageModelErrorCutTailRunes is the least tail dropped from masked text whose
// input was cut: covers a credential shape cut at the boundary.
const stageModelErrorCutTailRunes = 128

// stageModelErrorText masks gateway text for events: at most 4096 input
// runes, then every configured key value and key name, then the credential
// shapes every infra event strips, then at most 300 runes. The 300-rune cut
// runs after masking, and when the input was cut its tail (where a secret
// cut at the boundary would sit unmasked) is dropped, so truncation cannot
// leave a partial secret behind.
func stageModelErrorText(cfg *types.HubConfig, text string) string {
	if text == "" {
		return ""
	}
	text, cut := firstRunes(text, stageModelErrorInputMaxRunes)
	tail := stageModelErrorCutTailRunes
	if cfg != nil {
		for _, key := range cfg.LLMKeys {
			if key == nil {
				continue
			}
			for _, secret := range []string{key.APIKey, key.Name} {
				if secret = strings.TrimSpace(secret); secret != "" {
					text = strings.ReplaceAll(text, secret, "[redacted]")
					tail = max(tail, utf8.RuneCountInString(secret))
				}
			}
		}
	}
	text = redactInfraEventMessage(text)
	if cut {
		text = dropLastRunes(text, tail)
	}
	return truncateRunes(text, stageModelErrorMaxRunes)
}

// firstRunes returns the first n runes of s and whether s was longer.
func firstRunes(s string, n int) (string, bool) {
	count := 0
	for i := range s {
		if count == n {
			return s[:i], true
		}
		count++
	}
	return s, false
}

// dropLastRunes removes the last n runes of s.
func dropLastRunes(s string, n int) string {
	for ; n > 0 && s != ""; n-- {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}

// stageModelResetWait bounds the wait for a fallback reset ack in wait mode
// (v2). A variable so tests can shorten it.
var stageModelResetWait = 10 * time.Second

// stageModelOutcome is the result of applyStageModel / fallbackToDefault.
type stageModelOutcome struct {
	Status           string // applied | pending | unchanged | superseded | deferred | unconfirmed | fallback
	Reason           string // fallback reason iff Status == fallback; "lock_timeout" iff Status == unconfirmed
	Generation       int64
	ResetUnconfirmed bool // fallback in wait mode whose reset ack did not arrive (or could not be sent)
}

// lockStageModel takes the per-claw stage-model lock, waiting at most until
// ctx ends. Lock order: this lock, then s.llmLimitMu, then s.mu / cc.mu; it is
// never taken while holding any of those.
func (s *Server) lockStageModel(ctx context.Context, clawID string) (unlock func(), ok bool) {
	v, loaded := s.stageModelLocks.Load(clawID)
	if !loaded {
		v, _ = s.stageModelLocks.LoadOrStore(clawID, make(chan struct{}, 1))
	}
	sem := v.(chan struct{})
	release := func() { <-sem }
	select {
	case sem <- struct{}{}:
		return release, true
	default:
	}
	select {
	case sem <- struct{}{}:
		return release, true
	case <-ctx.Done():
		return nil, false
	}
}

// setAppliedModelIfGeneration confirms the desired model as applied, only
// while desired_model_generation still equals gen, so a late ack never
// overwrites a newer confirmation. ack.Model is never stored. A confirmed
// non-reset model clears model_fallback.
func (s *Server) setAppliedModelIfGeneration(clawID string, gen int64) bool {
	res, err := s.db.Exec(`UPDATE claws SET applied_model=desired_model,
		model_fallback=CASE WHEN desired_model<>? THEN '' ELSE model_fallback END
		WHERE id=? AND desired_model_generation=?`, stageModelDefault, clawID, gen)
	if err != nil {
		log.Printf("[stage-model] confirm applied model of claw %s: %v", shortID(clawID), err)
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func sessionModelAckApplied(ack types.SessionModelAck) bool {
	return ack.OK && (ack.Status == types.SessionModelStatusApplied || ack.Status == types.SessionModelStatusPending)
}

// fallbackInput describes one fallback to the default model (02 §4.4).
type fallbackInput struct {
	ClawID, StageID string
	Origin          string // stage | register | reapply | turn
	Requested       string // stage: the model that could not be used; other origins: desired_model read under the lock
	Reason          string // closed fallback reason set
	ErrorClass, Err string // from the ack, if any (ErrorClass already mapped to the closed set)
	BridgeModel     string // reapply/turn: ack.Model if it passes ParseStageModel
	FaultGen        int64  // generation the fault refers to; 0 = the caller holds the lock
	BridgeAtDefault bool   // the bridge already patched model:null
	Wait            bool   // v2: wait up to stageModelResetWait for the reset ack
	// ResetDispatch sends the reset with a blocking dispatch under the lock
	// (patch_rejected: the bridge restored a previous model).
	ResetDispatch bool
	// BridgeGen is the generation a stale ack reported (stale_generation):
	// the reset is stamped above it unless it is past the 24 h horizon.
	BridgeGen int64
}

// stageModelFallbackRecord is the claws.model_fallback JSON.
type stageModelFallbackRecord struct {
	Requested string    `json:"requested"`
	Reason    string    `json:"reason"`
	StageID   string    `json:"stage_id,omitempty"`
	At        time.Time `json:"at"`
}

// fallbackToDefault is the single fallback path (FR7): desired default at a
// new generation, reset frame, limit key back on the default provider, one
// event and one notice. It never stops the agent and never returns an error.
// Callers with FaultGen != 0 do not hold the lock; it is taken here.
func (s *Server) fallbackToDefault(ctx context.Context, in fallbackInput) stageModelOutcome {
	if in.FaultGen != 0 {
		lockCtx, cancel := context.WithTimeout(ctx, 2*sessionModelWait)
		unlock, ok := s.lockStageModel(lockCtx, in.ClawID)
		cancel()
		if !ok {
			log.Printf("[stage-model] claw %s: fallback (%s) skipped: stage model lock wait expired", shortID(in.ClawID), in.Reason)
			return stageModelOutcome{Status: stageModelStatusUnconfirmed, Reason: stageModelReasonLockTimeout}
		}
		defer unlock()
	}
	return s.fallbackToDefaultLocked(ctx, in)
}

func (s *Server) fallbackToDefaultLocked(ctx context.Context, in fallbackInput) stageModelOutcome {
	clawID := in.ClawID
	row, err := s.loadClawModelRow(clawID)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("[stage-model] claw %s: fallback (%s): read claw: %v", shortID(clawID), in.Reason, err)
		}
		return stageModelOutcome{Status: stageModelStatusSuperseded}
	}
	if in.FaultGen != 0 && row.Generation != in.FaultGen {
		if in.Origin == stageModelOriginStage {
			s.recordModelSelected(clawID, modelSelectedEvent{Origin: in.Origin, StageID: in.StageID,
				Requested: in.Requested, Previous: row.AppliedModel, Applied: row.AppliedModel,
				Generation: row.Generation, Status: stageModelStatusSuperseded})
		} else {
			s.logDroppedStageModelReport(clawID)
		}
		return stageModelOutcome{Status: stageModelStatusSuperseded, Generation: row.Generation}
	}
	if in.Origin != stageModelOriginStage {
		in.Requested = row.DesiredModel
	}
	cfg := s.hubConfigSnapshot()
	cc := s.liveClawConn(clawID)
	setFallbackPending := func(pending bool) {
		if cc != nil {
			cc.mu.Lock()
			cc.modelFallbackPending = pending
			cc.mu.Unlock()
		}
	}

	setFallbackPending(true)
	gen := nextStageModelGeneration(time.Now().UnixNano(), row.Generation, in.BridgeGen)
	record, _ := json.Marshal(stageModelFallbackRecord{Requested: displayStageModel(in.Requested), Reason: in.Reason, StageID: in.StageID, At: time.Now().UTC()})
	query := `UPDATE claws SET desired_model=?, desired_model_generation=?, model_fallback=?,
		applied_model=CASE WHEN ? THEN ? ELSE applied_model END WHERE id=?`
	args := []any{stageModelDefault, gen, string(record), in.BridgeAtDefault, stageModelDefault, clawID}
	if in.FaultGen != 0 {
		query += ` AND desired_model_generation=?`
		args = append(args, in.FaultGen)
	}
	if res, err := s.db.Exec(query, args...); err != nil {
		log.Printf("[stage-model] claw %s: persist fallback (%s): %v", shortID(clawID), in.Reason, err)
		setFallbackPending(false)
		if cc != nil {
			s.sendNextQueuedMessage(cc)
		}
		return stageModelOutcome{Status: stageModelStatusFallback, Reason: in.Reason, Generation: row.Generation}
	} else if n, _ := res.RowsAffected(); n == 0 {
		setFallbackPending(false)
		if cc != nil {
			s.sendNextQueuedMessage(cc)
		}
		return stageModelOutcome{Status: stageModelStatusSuperseded, Generation: row.Generation}
	}

	resetErr, resetUnconfirmed := s.sendFallbackReset(ctx, cc, in, gen, cfg)
	setFallbackPending(false)
	s.resetLimitKeyToDefault(cc, clawID, cfg, row)
	if cc != nil {
		s.sendNextQueuedMessage(cc)
	}

	errText := stageModelErrorText(cfg, in.Err)
	if resetErr != "" {
		if errText != "" {
			resetErr += "; " + errText
		}
		errText = truncateRunes(resetErr, stageModelErrorMaxRunes)
	}
	s.recordModelSelected(clawID, modelSelectedEvent{Origin: in.Origin, StageID: in.StageID,
		Requested: in.Requested, Previous: row.AppliedModel, Applied: stageModelDefault,
		Generation: gen, Status: stageModelStatusFallback, FallbackReason: in.Reason,
		ErrorClass: in.ErrorClass, Error: errText, BridgeModel: in.BridgeModel})
	s.publishHubNotice(clawID, fmt.Sprintf("[hub] ⚠ Stage %q: model %q could not be used (%s); continuing on the default model.",
		in.StageID, displayStageModel(in.Requested), in.Reason))
	return stageModelOutcome{Status: stageModelStatusFallback, Reason: in.Reason, Generation: gen, ResetUnconfirmed: resetUnconfirmed}
}

// sendFallbackReset writes the model:null frame at gen whenever the bridge
// has the capability, also when it already patched null (an idempotent sync
// to the new generation). It returns the text explaining a reset that was
// not confirmed, and whether a wait-mode reset stays unconfirmed.
func (s *Server) sendFallbackReset(ctx context.Context, cc *clawConn, in fallbackInput, gen int64, cfg *types.HubConfig) (resetErr string, unconfirmed bool) {
	payload := types.SessionModelPayload{Generation: gen, StageID: in.StageID}
	if !cc.hasCapability(types.CapabilitySessionModel) {
		if !in.Wait {
			return "", false
		}
		if cc == nil {
			return "reset not sent: claw not connected", true
		}
		return "reset not sent: bridge lacks session.model", true
	}
	if !in.Wait && !in.ResetDispatch {
		clawID := in.ClawID
		if err := s.sendSessionModelAsync(cc, payload, func(ack types.SessionModelAck, err error) {
			if err == nil && sessionModelAckApplied(ack) {
				s.setAppliedModelIfGeneration(clawID, gen)
				return
			}
			log.Printf("[stage-model] claw %s: reset to the default model not confirmed (generation %d)", shortID(clawID), gen)
		}); err != nil {
			log.Printf("[stage-model] claw %s: reset to the default model not sent: %v", shortID(clawID), err)
		}
		return "", false
	}
	wait := sessionModelWait
	if in.Wait {
		wait = stageModelResetWait
	}
	ack, err := s.dispatchSessionModelWithin(ctx, cc, payload, wait)
	switch {
	case err == nil && sessionModelAckApplied(ack):
		s.setAppliedModelIfGeneration(in.ClawID, gen)
		return "", false
	case errors.Is(err, errSessionModelTimeout):
		resetErr = fmt.Sprintf("reset not confirmed within %s", wait)
	case err != nil:
		resetErr = "reset not sent: claw disconnected"
	case ack.OK:
		resetErr = "reset not confirmed"
	default:
		resetErr = "reset rejected"
		if text := stageModelErrorText(cfg, ack.Error); text != "" {
			resetErr += ": " + text
		}
	}
	return resetErr, in.Wait
}

// resetLimitKeyToDefault points claws.limit_key back at the default
// (initial) provider's key identity, NULL only when that is the claw's own
// llm_key, then settles the park from that key's record.
func (s *Server) resetLimitKeyToDefault(cc *clawConn, clawID string, cfg *types.HubConfig, row clawModelRow) {
	if providers := clawLLMProvidersFromRow(cfg, clawID, row.RawProviders, row.LLMKey, row.DefaultModel); len(providers) > 0 {
		s.setClawLimitProvider(cc, clawID, providers[0])
	}
	s.seedLLMLimitForConnection(cc, clawID)
}

// bridgeReportMatches is the guard every VM-initiated report passes under
// the lock: it must name the hub's current generation and non-default
// desired model, so a stale, replayed or forged report cannot act.
func bridgeReportMatches(row clawModelRow, ack types.SessionModelAck) bool {
	return row.Generation == ack.Generation &&
		row.DesiredModel != "" && row.DesiredModel != stageModelDefault &&
		(ack.Model == "" || ack.Model == row.DesiredModel)
}

// bridgeFallbackReason maps a VM-supplied error class onto the closed set.
func bridgeFallbackReason(class string) string {
	switch class {
	case types.SessionModelErrorUnknownModel, types.SessionModelErrorModelNotFound,
		types.SessionModelErrorMissingAuth, types.SessionModelErrorAuthFailed,
		types.SessionModelErrorPatchRejected:
		return class
	}
	return stageModelReasonBridgeReported
}

// lockStageModelForReport takes the per-claw lock for a hub-side handler of
// a bridge ack; on expiry the report is dropped (the next stage or register
// re-send re-asserts the intent).
func (s *Server) lockStageModelForReport(clawID string) (func(), bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*sessionModelWait)
	defer cancel()
	unlock, ok := s.lockStageModel(ctx, clawID)
	if !ok {
		log.Printf("[stage-model] claw %s: session model report skipped: stage model lock wait expired", shortID(clawID))
	}
	return unlock, ok
}

// recordBridgeReapply confirms a bridge re-apply of the hub's current
// desired model: guarded applied_model, limit key on its provider, and a
// reapplied event only when applied_model changed.
func (s *Server) recordBridgeReapply(cc *clawConn, ack types.SessionModelAck) {
	clawID := cc.id
	unlock, ok := s.lockStageModelForReport(clawID)
	if !ok {
		return
	}
	defer unlock()
	row, err := s.loadClawModelRow(clawID)
	if err != nil || !bridgeReportMatches(row, ack) {
		s.logDroppedStageModelReport(clawID)
		return
	}
	changed := row.AppliedModel != row.DesiredModel && s.setAppliedModelIfGeneration(clawID, ack.Generation)
	s.limitKeyFollowsModel(s.liveClawConn(clawID), clawID, row.DesiredModel)
	if changed {
		s.recordModelSelected(clawID, modelSelectedEvent{Origin: stageModelOriginReapply,
			Requested: row.DesiredModel, Previous: row.AppliedModel, Applied: row.DesiredModel,
			Generation: row.Generation, Status: stageModelStatusReapplied})
	}
}

// recordBridgeFallback turns a guarded bridge fallback report (reapply or
// turn fell_back, turn !ok, or a register re-send answered stale+fell_back)
// into fallbackToDefault. Only the generation, FellBack, OK and the mapped
// class come from the VM; Requested is the hub's own desired_model and
// ack.Model is kept only as bridge_model when it is a valid id.
func (s *Server) recordBridgeFallback(cc *clawConn, ack types.SessionModelAck, origin string) {
	clawID := cc.id
	unlock, ok := s.lockStageModelForReport(clawID)
	if !ok {
		return
	}
	defer unlock()
	row, err := s.loadClawModelRow(clawID)
	if err != nil || !bridgeReportMatches(row, ack) {
		s.logDroppedStageModelReport(clawID)
		return
	}
	reason := bridgeFallbackReason(ack.ErrorClass)
	in := fallbackInput{ClawID: clawID, Origin: origin, Reason: reason, ErrorClass: reason, Err: ack.Error,
		FaultGen: ack.Generation, BridgeAtDefault: ack.FellBack}
	if _, err := types.ParseStageModel(ack.Model); err == nil {
		in.BridgeModel = ack.Model
	}
	if origin == stageModelOriginTurn {
		in.StageID = s.getPipelineStage(clawID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*sessionModelWait)
	defer cancel()
	s.fallbackToDefaultLocked(ctx, in)
}

// limitKeyFollowsModel moves claws.limit_key onto the key identity of the
// provider a confirmed model runs on, closing the gap before the next
// heartbeat reports it; a reset follows the default provider. Callers hold
// the per-claw stage-model lock (setClawLimitProvider is not serialized).
func (s *Server) limitKeyFollowsModel(cc *clawConn, clawID, model string) {
	if model == "" || model == stageModelDefault {
		row, err := s.loadClawModelRow(clawID)
		if err != nil {
			return
		}
		s.resetLimitKeyToDefault(cc, clawID, s.hubConfigSnapshot(), row)
		return
	}
	if provider, err := types.ParseStageModel(model); err == nil {
		s.setClawLimitProvider(cc, clawID, provider)
	}
}

// logDroppedStageModelReport logs a dropped bridge report at most once per
// claw per minute, without any VM-supplied text.
func (s *Server) logDroppedStageModelReport(clawID string) {
	s.logStageModelOncePerMinute(clawID, "claw %s: session model report dropped (stale or unverifiable)", clawID)
}

// logStageModelOncePerMinute logs format (one %s: the short claw id) at most
// once per minute per key: the VM drives these paths, so it must not be able
// to flood the log, and no VM-supplied text is logged.
func (s *Server) logStageModelOncePerMinute(key, format, clawID string) {
	nowAt := time.Now()
	if last, ok := s.stageModelDropLogAt.Load(key); ok && nowAt.Sub(last.(time.Time)) < time.Minute {
		return
	}
	s.stageModelDropLogAt.Store(key, nowAt)
	log.Printf("[stage-model] "+format, shortID(clawID))
}

// applyStageModel switches the claw's session to the stage's model, or back
// to the default for a stage without one (P5), and turns every unusable
// result into fallbackToDefault (P6). ctx bounds the lock wait and the ack
// wait. It never returns an error, never stops the agent, and must never
// run on a claw read loop (it blocks on the ack).
func (s *Server) applyStageModel(ctx context.Context, req stageModelRequest) stageModelOutcome {
	req.Model = strings.TrimSpace(req.Model)
	unlock, ok := s.lockStageModel(ctx, req.ClawID)
	if !ok {
		return s.stageModelLockTimeout(req)
	}
	defer unlock()

	clawID := req.ClawID
	row, err := s.loadClawModelRow(clawID)
	if err != nil {
		log.Printf("[stage-model] claw %s: stage %q: read claw: %v", shortID(clawID), req.StageID, err)
		return stageModelOutcome{Status: stageModelStatusDeferred}
	}
	stageEvent := func(status string, gen int64) modelSelectedEvent {
		return modelSelectedEvent{Origin: stageModelOriginStage, StageID: req.StageID, Requested: req.Model,
			Previous: row.AppliedModel, Applied: row.AppliedModel, Generation: gen, Status: status}
	}
	if s.stageModelSuperseded(ctx, req) {
		s.recordModelSelected(clawID, stageEvent(stageModelStatusSuperseded, row.Generation))
		return stageModelOutcome{Status: stageModelStatusSuperseded, Generation: row.Generation}
	}

	plan := planStageSwitch(req, s.loadClawModelSnapshot(clawID, row))
	switch plan.Kind {
	case planNoop:
		s.recordModelSelected(clawID, stageEvent(stageModelStatusUnchanged, row.Generation))
		return stageModelOutcome{Status: stageModelStatusUnchanged, Generation: row.Generation}
	case planFallback:
		return s.fallbackToDefaultLocked(ctx, s.stageFallback(req, plan.Reason))
	}

	gen := nextStageModelGeneration(time.Now().UnixNano(), row.Generation, 0)
	// A failed desired_model write dispatched nothing: Generation 0 tells the
	// v2 worker there is no intent to fall back from (retry uncounted).
	if !s.storeDesiredModel(clawID, plan.Target, gen, row.Generation) {
		return stageModelOutcome{Status: stageModelStatusDeferred}
	}
	deferred := func() stageModelOutcome {
		if req.Attempt <= 1 {
			s.recordModelSelected(clawID, stageEvent(stageModelStatusDeferred, gen))
		}
		return stageModelOutcome{Status: stageModelStatusDeferred, Generation: gen}
	}
	restamped := false
	for {
		payload := types.SessionModelPayload{Generation: gen, StageID: req.StageID}
		if plan.Target != stageModelDefault {
			target := plan.Target
			payload.Model = &target
		}
		ack, err := s.dispatchStageModel(ctx, clawID, payload)
		switch {
		case errors.Is(err, errSessionModelTimeout):
			return s.fallbackToDefaultLocked(ctx, s.stageFallback(req, stageModelReasonTimeout))
		case err != nil:
			return deferred()
		case sessionModelAckApplied(ack):
			s.setAppliedModelIfGeneration(clawID, gen)
			s.limitKeyFollowsModel(s.liveClawConn(clawID), clawID, plan.Target)
			ev := stageEvent(ack.Status, gen)
			ev.Applied = plan.Target
			if _, err := types.ParseStageModel(ack.Model); err == nil {
				ev.Resolved = ack.Model
			}
			s.recordModelSelected(clawID, ev)
			return stageModelOutcome{Status: ack.Status, Generation: gen}
		case ack.OK && ack.Status == types.SessionModelStatusStale:
			if restamped {
				in := s.stageFallback(req, stageModelReasonStaleGeneration)
				in.BridgeGen = ack.Generation
				return s.fallbackToDefaultLocked(ctx, in)
			}
			restamped = true
			next := nextStageModelGeneration(time.Now().UnixNano(), gen, ack.Generation)
			if !s.storeDesiredModel(clawID, plan.Target, next, gen) {
				return stageModelOutcome{Status: stageModelStatusDeferred}
			}
			gen = next
		case !ack.OK && !ack.Transient:
			in := s.stageFallback(req, stageModelReasonPatchRejected)
			in.ErrorClass = stageModelReasonPatchRejected
			in.Err = ack.Error
			in.ResetDispatch = true
			return s.fallbackToDefaultLocked(ctx, in)
		default:
			// Transient (gateway not ready): the bridge kept the intent and
			// re-applies it on the next session event.
			return deferred()
		}
	}
}

// stageModelLockTimeout answers a switch whose per-claw lock wait expired:
// the lock holder owns the intent, so nothing is written or sent and it is
// not a fallback (CP-1). v1 continues with on_enter; v2 retries uncounted.
func (s *Server) stageModelLockTimeout(req stageModelRequest) stageModelOutcome {
	var applied string
	var gen int64
	_ = s.db.QueryRow(`SELECT applied_model, desired_model_generation FROM claws WHERE id=?`, req.ClawID).Scan(&applied, &gen)
	s.recordModelSelected(req.ClawID, modelSelectedEvent{Origin: stageModelOriginStage, StageID: req.StageID,
		Requested: req.Model, Previous: applied, Applied: applied, Generation: gen,
		Status: stageModelStatusUnconfirmed, FallbackReason: stageModelReasonLockTimeout})
	s.publishHubNotice(req.ClawID, fmt.Sprintf("[hub] ⚠ Model switch for stage %q could not be confirmed; continuing.", req.StageID))
	return stageModelOutcome{Status: stageModelStatusUnconfirmed, Reason: stageModelReasonLockTimeout, Generation: gen}
}

// stageFallback is the fallbackToDefault input of a stage-origin fallback
// decided while the caller holds the lock.
func (s *Server) stageFallback(req stageModelRequest, reason string) fallbackInput {
	return fallbackInput{ClawID: req.ClawID, StageID: req.StageID, Origin: stageModelOriginStage,
		Requested: displayStageModel(req.Model), Reason: reason, Wait: req.WaitReset}
}

// stageModelSuperseded re-reads the claw's current stage (v1
// claws.pipeline_stage, v2 the run's state): the only source of superseded.
func (s *Server) stageModelSuperseded(ctx context.Context, req stageModelRequest) bool {
	if req.RunID == "" {
		return s.getPipelineStage(req.ClawID) != req.StageID
	}
	run, err := s.workflowV2Store().GetRun(ctx, req.RunID)
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	if err != nil {
		log.Printf("[stage-model] claw %s: read workflow v2 run %s: %v", shortID(req.ClawID), shortID(req.RunID), err)
		return false
	}
	return run.State != req.StageID
}

// storeDesiredModel writes the desired model at gen, guarded on the
// generation the caller read under the lock.
func (s *Server) storeDesiredModel(clawID, model string, gen, prev int64) bool {
	res, err := s.db.Exec(`UPDATE claws SET desired_model=?, desired_model_generation=? WHERE id=? AND desired_model_generation=?`, model, gen, clawID, prev)
	if err != nil {
		log.Printf("[stage-model] claw %s: store desired model: %v", shortID(clawID), err)
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// dispatchStageModel sends payload to the claw's live connection that has
// the capability; when that connection is gone or closes during the wait,
// it dispatches once more on a newer one.
func (s *Server) dispatchStageModel(ctx context.Context, clawID string, payload types.SessionModelPayload) (types.SessionModelAck, error) {
	cc := s.liveClawConn(clawID)
	if !cc.hasCapability(types.CapabilitySessionModel) {
		return types.SessionModelAck{}, errClawNotConnected
	}
	ack, err := s.dispatchSessionModel(ctx, cc, payload)
	if errors.Is(err, errClawNotConnected) || errors.Is(err, errClawDisconnected) {
		if next := s.liveClawConn(clawID); next != cc && next.hasCapability(types.CapabilitySessionModel) {
			return s.dispatchSessionModel(ctx, next, payload)
		}
	}
	return ack, err
}

// storedSessionModel reads the claw's desired session model and generation.
func (s *Server) storedSessionModel(clawID string) (model string, gen int64) {
	_ = s.db.QueryRow(`SELECT desired_model, desired_model_generation FROM claws WHERE id=?`, clawID).Scan(&model, &gen)
	return model, gen
}

// resendSessionModelOnRegister re-sends the stored desired model, at its
// stored generation, to a bridge that just registered, before the queue is
// drained. It writes the frame synchronously and never waits for the ack
// (the read loop has not started; NFR7): ack handling and fallbacks run on
// other goroutines. It clears sessionModelResendPending when it returns, so
// queued messages reach the bridge after the frame.
func (s *Server) resendSessionModelOnRegister(cc *clawConn, clawID string) {
	defer func() {
		cc.mu.Lock()
		cc.sessionModelResendPending = false
		cc.mu.Unlock()
	}()
	desired, gen := s.storedSessionModel(clawID)
	if desired == "" || gen == 0 {
		return
	}
	if !cc.hasCapability(types.CapabilitySessionModel) {
		if desired != stageModelDefault {
			s.safeGo("session model register fallback", func() {
				s.fallbackToDefault(context.Background(), fallbackInput{ClawID: clawID, Origin: stageModelOriginRegister,
					Reason: stageModelReasonBridgeLacksCapability, FaultGen: gen})
			})
		}
		return
	}
	payload := types.SessionModelPayload{Generation: gen}
	if desired != stageModelDefault {
		model := desired
		payload.Model = &model
	}
	if err := s.sendSessionModelAsync(cc, payload, func(ack types.SessionModelAck, err error) {
		s.handleRegisterResendAck(cc, clawID, desired, gen, ack, err)
	}); err != nil {
		log.Printf("[stage-model] claw %s: register re-send not written: %v", shortID(clawID), err)
	}
}

// handleRegisterResendAck maps the ack of a register re-send. Register
// statuses are only resent and fallback; transient failures and a stale
// answer without fell_back (the bridge holds a newer intent) are log-only.
func (s *Server) handleRegisterResendAck(cc *clawConn, clawID, desired string, gen int64, ack types.SessionModelAck, err error) {
	registerFallback := func(reason string) {
		if desired == stageModelDefault {
			log.Printf("[stage-model] claw %s: register re-send of the default model not confirmed (%s)", shortID(clawID), reason)
			return
		}
		in := fallbackInput{ClawID: clawID, Origin: stageModelOriginRegister, Reason: reason, FaultGen: gen}
		if reason == stageModelReasonPatchRejected {
			in.ErrorClass = reason
			in.Err = ack.Error
		}
		s.fallbackToDefault(context.Background(), in)
	}
	switch {
	case errors.Is(err, errSessionModelTimeout):
		registerFallback(stageModelReasonTimeout)
	case err != nil:
		log.Printf("[stage-model] claw %s: register re-send not confirmed: %v", shortID(clawID), err)
	case sessionModelAckApplied(ack):
		s.recordRegisterResent(clawID, gen, ack)
	case ack.OK && ack.Status == types.SessionModelStatusStale && ack.FellBack:
		s.recordBridgeFallback(cc, ack, stageModelOriginRegister)
	case !ack.OK && !ack.Transient:
		registerFallback(stageModelReasonPatchRejected)
	default:
		log.Printf("[stage-model] claw %s: register re-send not applied (ok=%v transient=%v)", shortID(clawID), ack.OK, ack.Transient)
	}
}

// recordRegisterResent confirms a re-sent desired model still current at gen.
func (s *Server) recordRegisterResent(clawID string, gen int64, ack types.SessionModelAck) {
	unlock, ok := s.lockStageModelForReport(clawID)
	if !ok {
		return
	}
	defer unlock()
	row, err := s.loadClawModelRow(clawID)
	if err != nil || row.Generation != gen || !s.setAppliedModelIfGeneration(clawID, gen) {
		return
	}
	s.limitKeyFollowsModel(s.liveClawConn(clawID), clawID, row.DesiredModel)
	ev := modelSelectedEvent{Origin: stageModelOriginRegister, Requested: row.DesiredModel,
		Previous: row.AppliedModel, Applied: row.DesiredModel, Generation: gen, Status: stageModelStatusResent}
	if _, err := types.ParseStageModel(ack.Model); err == nil {
		ev.Resolved = ack.Model
	}
	s.recordModelSelected(clawID, ev)
}

// clawStageModelsEnabled reports whether the claw was created with per-stage
// models in mind (claws.stage_models not NULL); older claws never switch.
func (s *Server) clawStageModelsEnabled(clawID string) bool {
	var enabled bool
	if err := s.db.QueryRow(`SELECT stage_models IS NOT NULL FROM claws WHERE id=?`, clawID).Scan(&enabled); err != nil {
		return false
	}
	return enabled
}
