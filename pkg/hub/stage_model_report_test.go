package hub

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// ---- register re-send (T-B3.11, T-B3.12, T-B3.32) ----

// T-B3.11: the stored model is re-sent at its stored generation before any
// queued message reaches the bridge.
func TestRegisterResendsDesiredModelBeforeQueuedMessages(t *testing.T) {
	for _, tc := range []struct {
		name, desired, wire string
	}{
		{"model", smOpenAIModel, smOpenAIModel},
		{"default", stageModelDefault, "null"},
		{"never switched", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ts := smServer(t, nil)
			const id = "sm-register"
			var gen int64
			if tc.desired != "" {
				gen = 1234
			}
			smInsertClaw(t, s, id, smClawOpts{Desired: tc.desired, Gen: gen})
			smQueueMessage(t, s, id, "queued-1", "queued work")
			b := smConnect(t, s, ts, id, true, smApply)
			if tc.desired == "" {
				seq := b.waitSequence(1)
				if seq[0] != "message:queued work" || len(b.sessionModels()) != 0 {
					t.Fatalf("frames = %v, want only the queued message", seq)
				}
				b.heartbeat()
				if len(smEvents(t, s, id)) != 0 {
					t.Fatal("a claw that never switched got a model event")
				}
				return
			}
			seq := b.waitSequence(2)
			if seq[0] != "model:"+tc.wire || seq[1] != "message:queued work" {
				t.Fatalf("frames = %v, want the re-send before the queued message", seq)
			}
			if p := b.sessionModels()[0]; p.Generation != gen {
				t.Fatalf("re-send generation = %d, want the stored %d", p.Generation, gen)
			}
			evs := smWaitEvents(t, s, id, 1)
			if evs[0].str("origin") != "register" || evs[0].str("status") != "resent" || evs[0].gen() != gen {
				t.Fatalf("event = %s", evs[0].Raw)
			}
			if row := smRow(t, s, id); row.Applied != tc.desired || row.Gen != gen {
				t.Fatalf("row = %+v", row)
			}
		})
	}
}

// Both session-model delivery blocks hold queued messages back.
func TestSessionModelBlocksQueuedDelivery(t *testing.T) {
	for _, tc := range []struct {
		name string
		cc   *clawConn
	}{
		{"register re-send pending", &clawConn{sessionModelResendPending: true}},
		{"fallback reset pending", &clawConn{modelFallbackPending: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := smServer(t, nil)
			const id = "sm-gate"
			smInsertClaw(t, s, id, smClawOpts{})
			smQueueMessage(t, s, id, "gated-1", "gated")
			tc.cc.id, tc.cc.tenantID = id, "test-tenant-id"
			s.sendNextQueuedMessage(tc.cc) // conn is nil: any delivery attempt would panic
			var delivered int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id='gated-1' AND delivered_at IS NOT NULL`).Scan(&delivered); err != nil {
				t.Fatal(err)
			}
			if delivered != 0 || tc.cc.awaitingResponse {
				t.Fatal("queued message delivered while a session model frame is owed")
			}
		})
	}
}

// T-B3.12: register statuses are only resent and fallback.
func TestRegisterResendRejectedFallsBack(t *testing.T) {
	t.Run("transient is log only", func(t *testing.T) {
		logs := smCaptureLog(t)
		s, ts := smServer(t, nil)
		const id = "sm-reg-transient"
		smInsertClaw(t, s, id, smClawOpts{Desired: smOpenAIModel, Gen: 77, Applied: smHaikuModel})
		b := smConnect(t, s, ts, id, true, smTransient)
		smWaitLog(t, logs, "register re-send not applied", 1)
		if row := smRow(t, s, id); row.Desired != smOpenAIModel || row.Gen != 77 || row.Applied != smHaikuModel || row.Fallback != "" {
			t.Fatalf("row = %+v", row)
		}
		if len(smEvents(t, s, id)) != 0 || len(smNotices(t, s, id)) != 0 || len(b.sessionModels()) != 1 {
			t.Fatal("a transient re-send acted")
		}
	})
	t.Run("newer desired is not clobbered", func(t *testing.T) {
		logs := smCaptureLog(t)
		s, ts := smServer(t, nil)
		const id = "sm-reg-newer"
		smInsertClaw(t, s, id, smClawOpts{Desired: smOpenAIModel, Gen: 77})
		b := smConnect(t, s, ts, id, true, smWithhold)
		resend := b.waitSessionModels(1)[0]
		smSetModelState(t, s, id, smHaikuModel, 78, smHaikuModel)
		b.sendAck(*smReject("late rejection")(resend))
		smWaitLog(t, logs, smDropLog, 1)
		if row := smRow(t, s, id); row.Desired != smHaikuModel || row.Gen != 78 || row.Fallback != "" {
			t.Fatalf("row = %+v", row)
		}
		if len(smEvents(t, s, id)) != 0 || len(smNotices(t, s, id)) != 0 || len(b.sessionModels()) != 1 {
			t.Fatal("a superseded register rejection acted")
		}
	})
	t.Run("default re-send rejected is log only", func(t *testing.T) {
		logs := smCaptureLog(t)
		s, ts := smServer(t, nil)
		const id = "sm-reg-default"
		smInsertClaw(t, s, id, smClawOpts{Desired: stageModelDefault, Gen: 77})
		smConnect(t, s, ts, id, true, smReject("no"))
		smWaitLog(t, logs, "register re-send of the default model not confirmed", 1)
		if row := smRow(t, s, id); row.Desired != stageModelDefault || row.Gen != 77 || row.Fallback != "" {
			t.Fatalf("row = %+v", row)
		}
		if len(smEvents(t, s, id)) != 0 {
			t.Fatal("event for a rejected default re-send")
		}
	})
	// Rejection and missing capability are covered row by row in
	// TestFallbackToDefaultFromEveryTrigger.
}

// T-B3.32: a re-send answered stale + fell_back converges through the
// guarded bridge-fallback path; a lost or late queued report changes nothing.
func TestRegisterResendStaleFellBackConvergesWithoutQueue(t *testing.T) {
	const gen = 900
	staleFellBack := func(p types.SessionModelPayload) *types.SessionModelAck {
		return &types.SessionModelAck{RequestID: p.RequestID, Source: types.SessionModelSourceRequest, Generation: gen,
			OK: true, Status: types.SessionModelStatusStale, FellBack: true, ErrorClass: "patch_rejected"}
	}
	report := types.SessionModelAck{Source: types.SessionModelSourceReapply, FellBack: true, Status: types.SessionModelStatusFellBack,
		ErrorClass: "patch_rejected", Model: smOpenAIModel, Generation: gen}
	check := func(t *testing.T, s *Server, b *smBridge, id string) {
		t.Helper()
		row := smAssertFallbackState(t, s, id, gen, "", smOpenAIModel, "patch_rejected")
		if row.Applied != stageModelDefault {
			t.Fatalf("applied_model = %q", row.Applied)
		}
		frames := b.sessionModels()
		if len(frames) != 2 || smWire(frames[1]) != "null" || frames[1].Generation != row.Gen {
			t.Fatalf("frames = %+v", frames)
		}
	}
	t.Run("report lost", func(t *testing.T) {
		s, ts := smServer(t, nil)
		const id = "sm-stale-fb"
		smInsertClaw(t, s, id, smClawOpts{Desired: smOpenAIModel, Gen: gen, Applied: smOpenAIModel})
		b := smConnect(t, s, ts, id, true, smSeq(staleFellBack, smApply))
		smWaitEvents(t, s, id, 1)
		b.waitSessionModels(2)
		if ev := smEvents(t, s, id)[0]; ev.str("origin") != "register" {
			t.Fatalf("event = %s", ev.Raw)
		}
		check(t, s, b, id)
	})
	t.Run("report after the re-send", func(t *testing.T) {
		s, ts := smServer(t, nil)
		const id = "sm-stale-fb-late"
		smInsertClaw(t, s, id, smClawOpts{Desired: smOpenAIModel, Gen: gen, Applied: smOpenAIModel})
		b := smConnect(t, s, ts, id, true, smSeq(staleFellBack, smApply))
		smWaitEvents(t, s, id, 1)
		b.waitSessionModels(2)
		b.sendAck(report)
		b.settleReports()
		check(t, s, b, id)
	})
	t.Run("report before the re-send answer", func(t *testing.T) {
		logs := smCaptureLog(t)
		s, ts := smServer(t, nil)
		const id = "sm-stale-fb-early"
		smInsertClaw(t, s, id, smClawOpts{Desired: smOpenAIModel, Gen: gen, Applied: smOpenAIModel})
		b := smConnect(t, s, ts, id, true, smWithhold)
		resend := b.waitSessionModels(1)[0]
		b.setReply(smApply)
		b.sendAck(report)
		smWaitEvents(t, s, id, 1)
		b.waitSessionModels(2)
		b.sendAck(*staleFellBack(resend))
		smWaitLog(t, logs, smDropLog, 1)
		if ev := smEvents(t, s, id)[0]; ev.str("origin") != "reapply" {
			t.Fatalf("event = %s", ev.Raw)
		}
		check(t, s, b, id)
	})
}

// ---- bridge reports (T-B3.10, T-B3.27–T-B3.29, T-B3.31) ----

// T-B3.10: reports are handled off the read loop.
func TestSessionModelAckRoutingOffReadLoop(t *testing.T) {
	t.Run("reapply confirms", func(t *testing.T) {
		s, ts := smServer(t, nil)
		const id = "sm-reapply"
		smInsertClaw(t, s, id, smClawOpts{})
		b := smConnect(t, s, ts, id, true, smApply)
		smSetModelState(t, s, id, smOpenAIModel, 61, smOpenAIModel)
		reapply := types.SessionModelAck{Source: types.SessionModelSourceReapply, OK: true, Status: types.SessionModelStatusReapplied, Model: smOpenAIModel, Generation: 61}
		b.sendAck(reapply)
		b.settleReports()
		if len(smEvents(t, s, id)) != 0 {
			t.Fatal("re-apply of the already applied model produced an event")
		}
		// After a deferred switch applied_model lags: the re-apply confirms it.
		smSetModelState(t, s, id, smOpenAIModel, 62, "")
		reapply.Generation = 62
		b.sendAck(reapply)
		b.settleReports()
		row := smRow(t, s, id)
		if row.Applied != smOpenAIModel || row.LimitKey.String != smOpenAIKey {
			t.Fatalf("row = %+v", row)
		}
		evs := smEvents(t, s, id)
		if len(evs) != 1 || evs[0].str("status") != "reapplied" || evs[0].str("origin") != "reapply" || evs[0].str("previous_model") != stageModelDefault {
			t.Fatalf("events = %+v", evs)
		}
		if len(b.sessionModels()) != 0 {
			t.Fatal("re-apply caused a frame")
		}
	})
	t.Run("fallback does not block the read loop", func(t *testing.T) {
		s, ts := smServer(t, nil)
		const id = "sm-offloop"
		smInsertClaw(t, s, id, smClawOpts{})
		b := smConnect(t, s, ts, id, true, smApply)
		smSetModelState(t, s, id, smOpenAIModel, 70, smOpenAIModel)
		unlock, ok := s.lockStageModel(context.Background(), id)
		if !ok {
			t.Fatal("lock")
		}
		b.sendAck(types.SessionModelAck{Source: types.SessionModelSourceTurn, OK: true, FellBack: true, ErrorClass: "unknown_model", Generation: 70})
		// The report handler waits for the lock; the read loop keeps going.
		b.heartbeat()
		b.send("message", types.HubMessage{Content: "a reply while the fallback waits"})
		smEventually(t, func() bool {
			var n int
			_ = s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=? AND role='claw' AND content=?`, id, "a reply while the fallback waits").Scan(&n)
			return n == 1
		}, "reply persisted")
		if len(smEvents(t, s, id)) != 0 {
			t.Fatal("fallback ran while the lock was held")
		}
		unlock()
		smWaitEvents(t, s, id, 1)
		smAssertFallbackState(t, s, id, 70, smStage, smOpenAIModel, "unknown_model")
	})
}

// Real generations are nanosecond timestamps above 2^53 with all 19 digits
// significant (a Linux clock, or a stored+1 bump): a bridge report naming the
// generation the hub wrote must pass the guard over the wire.
func TestBridgeReportAcceptsNanosecondGeneration(t *testing.T) {
	for _, source := range []string{types.SessionModelSourceReapply, types.SessionModelSourceTurn} {
		t.Run(source, func(t *testing.T) {
			s, ts := smServer(t, nil)
			const id = "sm-ns-generation"
			smInsertClaw(t, s, id, smClawOpts{})
			b := smConnect(t, s, ts, id, true, smApply)
			gen := time.Now().UnixNano()/1000*1000 + 123
			smSetModelState(t, s, id, smOpenAIModel, gen, smOpenAIModel)
			b.sendAck(types.SessionModelAck{Source: source, OK: source == types.SessionModelSourceTurn, FellBack: true,
				Status: types.SessionModelStatusFellBack, ErrorClass: "unknown_model", Model: smOpenAIModel, Generation: gen})
			b.settleReports()
			stage := ""
			if source == types.SessionModelSourceTurn {
				stage = smStage
			}
			smAssertFallbackState(t, s, id, gen, stage, smOpenAIModel, "unknown_model")
		})
	}
}

// T-B3.29: at most one report goroutine per claw; unknown sources ignored.
func TestBridgeAckGoroutineCapAndUnknownSource(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-cap-claw"
	smInsertClaw(t, s, id, smClawOpts{})
	b := smConnect(t, s, ts, id, true, smApply)
	smSetModelState(t, s, id, smOpenAIModel, 80, smOpenAIModel)
	for _, ack := range []types.SessionModelAck{
		{Source: "x", OK: true, FellBack: true, Generation: 80},
		{Source: "", OK: true, FellBack: true, Generation: 80},
		{Source: types.SessionModelSourceRequest, OK: false, Generation: 80},
	} {
		b.sendAck(ack)
	}
	b.settleReports()
	if row := smRow(t, s, id); row.Desired != smOpenAIModel || row.Gen != 80 || len(smEvents(t, s, id)) != 0 {
		t.Fatalf("unknown sources acted: %+v", row)
	}

	unlock, ok := s.lockStageModel(context.Background(), id)
	if !ok {
		t.Fatal("lock")
	}
	for range 100 {
		b.sendAck(types.SessionModelAck{Source: types.SessionModelSourceTurn, OK: true, FellBack: true, ErrorClass: "unknown_model", Generation: 80})
	}
	b.heartbeat()
	unlock()
	b.settleReports()
	smAssertFallbackState(t, s, id, 80, smStage, smOpenAIModel, "unknown_model")
	if frames := b.sessionModels(); len(frames) != 1 {
		t.Fatalf("frames = %+v, want one reset", frames)
	}
}

// A report arriving while another is handled is kept (the latest one per
// claw) and handled next, not dropped: a turn fallback behind an in-flight
// re-apply still falls back.
func TestBridgeReportBehindInFlightReportIsCoalesced(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-coalesce"
	smInsertClaw(t, s, id, smClawOpts{})
	b := smConnect(t, s, ts, id, true, smApply)
	smSetModelState(t, s, id, smOpenAIModel, 90, "")
	unlock, ok := s.lockStageModel(context.Background(), id)
	if !ok {
		t.Fatal("lock")
	}
	b.sendAck(types.SessionModelAck{Source: types.SessionModelSourceReapply, OK: true, Status: types.SessionModelStatusReapplied, Model: smOpenAIModel, Generation: 90})
	b.sendAck(types.SessionModelAck{Source: types.SessionModelSourceTurn, OK: true, FellBack: true, Status: types.SessionModelStatusFellBack, ErrorClass: "unknown_model", Generation: 90})
	b.heartbeat()
	unlock()
	b.settleReports()
	if evs := smEventsWithStatus(t, s, id, stageModelStatusReapplied); len(evs) != 1 {
		t.Fatalf("reapplied events = %+v, want the in-flight re-apply handled", evs)
	}
	smAssertFallbackState(t, s, id, 90, smStage, smOpenAIModel, "unknown_model")
}

// Acks naming no pending request come from the VM: their log is rate-limited
// per claw like dropped reports.
func TestUnknownSessionModelAckLogRateLimited(t *testing.T) {
	logs := smCaptureLog(t)
	s, ts := smServer(t, nil)
	const id = "sm-unknown-ack"
	smInsertClaw(t, s, id, smClawOpts{})
	b := smConnect(t, s, ts, id, true, smApply)
	for i := range 5 {
		b.sendAck(types.SessionModelAck{Source: types.SessionModelSourceRequest, RequestID: "unknown-" + strings.Repeat("x", i+1), OK: true})
	}
	b.heartbeat()
	if n := logs.count("ack for an unknown session_model request dropped"); n != 1 {
		t.Fatalf("unknown ack log lines = %d, want 1 per claw per minute", n)
	}
}

// An oversized ack error is cut before masking; a key cut at that boundary
// must not survive as an unmasked fragment.
func TestStageModelErrorTextCutInputLeavesNoPartialSecret(t *testing.T) {
	key := strings.Repeat("x.", 100)
	cfg := &types.HubConfig{LLMKeys: types.LLMKeysList{{Name: "long-key", Provider: "openai", APIKey: key}}}
	out := stageModelErrorText(cfg, strings.Repeat(key, 21))
	if strings.Contains(out, key[:20]) || utf8.RuneCountInString(out) > stageModelErrorMaxRunes {
		t.Fatalf("error text = %q, want masked, without a key fragment, at most 300 runes", out)
	}
}

// T-B3.28 / T-B3.31: reports that do not name the hub's current intent are
// dropped whole; drops log at most once per claw per minute, without VM text.
func TestForgedBridgeAckDropped(t *testing.T) {
	logs := smCaptureLog(t)
	s, _ := smServer(t, nil)
	huge := strings.Repeat("Z", 10<<10)
	for _, tc := range []struct {
		name    string
		desired string
		ack     types.SessionModelAck
	}{
		{"older generation", smOpenAIModel, types.SessionModelAck{Generation: 99}},
		{"newer generation", smOpenAIModel, types.SessionModelAck{Generation: 101}},
		{"never switched", "", types.SessionModelAck{Generation: 100}},
		{"desired default", stageModelDefault, types.SessionModelAck{Generation: 100}},
		{"different valid model", smOpenAIModel, types.SessionModelAck{Generation: 100, Model: smHaikuModel}},
		{"malformed model", smOpenAIModel, types.SessionModelAck{Generation: 100, Model: "openai/gpt$(id)"}},
		{"json injection model", smOpenAIModel, types.SessionModelAck{Generation: 100, Model: `"},"x`}},
		{"10 KB model", smOpenAIModel, types.SessionModelAck{Generation: 100, Model: huge}},
	} {
		for _, source := range []string{types.SessionModelSourceReapply, types.SessionModelSourceTurn} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				id := "sm-forged-" + strings.ReplaceAll(tc.name, " ", "-") + "-" + source
				smInsertClaw(t, s, id, smClawOpts{})
				smSetModelState(t, s, id, tc.desired, 100, tc.desired)
				before := smRow(t, s, id)
				cc := &clawConn{id: id, tenantID: "test-tenant-id"}
				dropsBefore := logs.count(smDropLog)
				ack := tc.ack
				ack.Source = source
				ack.ErrorClass = "unknown_model"
				for range 3 {
					ack.FellBack, ack.OK = true, true
					s.recordBridgeFallback(cc, ack, source)
					if source == types.SessionModelSourceReapply {
						s.recordBridgeReapply(cc, ack)
					}
				}
				if after := smRow(t, s, id); after != before {
					t.Fatalf("row changed: %+v -> %+v", before, after)
				}
				if len(smEvents(t, s, id)) != 0 || len(smNotices(t, s, id)) != 0 {
					t.Fatal("dropped report produced an event or notice")
				}
				if n := logs.count(smDropLog) - dropsBefore; n != 1 {
					t.Fatalf("drop log lines = %d, want 1 per claw per minute", n)
				}
			})
		}
	}
	for _, leak := range []string{"gpt$(id)", `"},"x`, huge[:64]} {
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("log carries VM text %q", leak)
		}
	}
}

// T-B3.27: of an accepted report only Generation, FellBack, OK and the
// mapped class reach hub state.
func TestBridgeFallbackAckFieldsAreUntrusted(t *testing.T) {
	cfg := &types.HubConfig{LLMKeys: smKeys()}
	s, _ := smServer(t, cfg)
	injection := "\"},\"reason\":\"x\n\x00sk-test-openai " + strings.Repeat("é", 10<<10)
	for _, tc := range []struct {
		name, source, class, model string
		wantReason, wantBridge     string
	}{
		{"unknown class", types.SessionModelSourceReapply, `"},"reason":"x`, "", stageModelReasonBridgeReported, ""},
		{"class with newline", types.SessionModelSourceTurn, "unknown_model\n", smOpenAIModel, stageModelReasonBridgeReported, smOpenAIModel},
		{"known class", types.SessionModelSourceTurn, "auth_failed", "", "auth_failed", ""},
		{"10 KB class", types.SessionModelSourceReapply, strings.Repeat("c", 10<<10), smOpenAIModel, stageModelReasonBridgeReported, smOpenAIModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "sm-untrusted-" + strings.ReplaceAll(tc.name, " ", "-")
			smInsertClaw(t, s, id, smClawOpts{})
			smSetModelState(t, s, id, smOpenAIModel, 100, smOpenAIModel)
			s.recordBridgeFallback(&clawConn{id: id, tenantID: "test-tenant-id"}, types.SessionModelAck{
				Source: tc.source, OK: true, FellBack: true, Generation: 100, ErrorClass: tc.class, Model: tc.model, Error: injection,
			}, tc.source)
			stage := ""
			if tc.source == types.SessionModelSourceTurn {
				stage = smStage
			}
			smAssertFallbackState(t, s, id, 100, stage, smOpenAIModel, tc.wantReason)
			ev := smEvents(t, s, id)[0]
			if ev.str("requested_model") != smOpenAIModel || ev.str("bridge_model") != tc.wantBridge {
				t.Fatalf("event = %.400s", ev.Raw)
			}
			if _, ok := ev.Detail["bridge_model"]; ok != (tc.wantBridge != "") {
				t.Fatalf("bridge_model presence wrong: %.400s", ev.Raw)
			}
			if ev.str("error_class") != tc.wantReason {
				t.Fatalf("error_class = %q, want the mapped %q", ev.str("error_class"), tc.wantReason)
			}
			errText := ev.str("error")
			if utf8.RuneCountInString(errText) > 300 || strings.Contains(errText, "sk-test-openai") {
				t.Fatalf("error not truncated/masked: %d runes", utf8.RuneCountInString(errText))
			}
		})
	}
}

// ---- delivery order and turns (T-B3.22, T-B3.26) ----

// T-B3.26: a turn fallback on a claw parked by the stage provider sends the
// reset before the queued message it unparks.
func TestFallbackResetPrecedesDeliveryOnUnpark(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-unpark"
	smInsertClaw(t, s, id, smClawOpts{LimitKey: smOpenAIKey})
	smInsertLimitRecord(t, s, smOpenAIKey, time.Now().Add(time.Hour), false)
	b := smConnect(t, s, ts, id, true, smApply)
	cc := s.liveClawConn(id)
	cc.mu.RLock()
	parked := !cc.llmLimitedUntil.IsZero()
	cc.mu.RUnlock()
	if !parked {
		t.Fatal("claw not parked by the openai key's limit")
	}
	smSetModelState(t, s, id, smOpenAIModel, 300, smOpenAIModel)
	smQueueMessage(t, s, id, "parked-1", "parked work")
	b.sendAck(types.SessionModelAck{Source: types.SessionModelSourceTurn, OK: true, FellBack: true, ErrorClass: "unknown_model", Model: smOpenAIModel, Generation: 300})
	seq := b.waitSequence(2)
	if seq[0] != "model:null" || seq[1] != "message:parked work" {
		t.Fatalf("frames = %v, want the reset before the unparked message", seq)
	}
	smWaitEvents(t, s, id, 1)
	row := smAssertFallbackState(t, s, id, 300, smStage, smOpenAIModel, "unknown_model")
	if row.LimitKey.Valid || row.LimitedUntil != 0 {
		t.Fatalf("row = %+v, want limit_key NULL and unparked", row)
	}
	// A heartbeat right after does not deadlock with the lock order.
	b.heartbeat()
}

// T-B3.22: a turn fallback report next to the turn's reply duplicates nothing.
func TestTurnFallbackNoDuplicateMessage(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-turn-nodup"
	smInsertClaw(t, s, id, smClawOpts{})
	b := smConnect(t, s, ts, id, true, smApply)
	smSetModelState(t, s, id, smOpenAIModel, 400, smOpenAIModel)
	s.injectMessage(id, "do the stage work", "user")
	seq := b.waitSequence(1)
	if seq[0] != "message:do the stage work" {
		t.Fatalf("frames = %v", seq)
	}
	b.sendAck(types.SessionModelAck{Source: types.SessionModelSourceTurn, OK: true, FellBack: true, ErrorClass: "unknown_model", Model: smOpenAIModel, Generation: 400})
	smWaitEvents(t, s, id, 1)
	b.send("message", types.HubMessage{Content: "the retried turn's reply"})
	b.settleReports()
	var replies int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE claw_id=? AND role='claw'`, id).Scan(&replies); err != nil {
		t.Fatal(err)
	}
	if replies != 1 {
		t.Fatalf("claw replies = %d, want 1", replies)
	}
	if n := len(b.messageFrames()); n != 1 {
		t.Fatalf("message frames = %d, want the inject once", n)
	}
	if seq := b.sequence(); len(seq) != 2 || seq[1] != "model:null" {
		t.Fatalf("frames = %v", seq)
	}
	cc := s.liveClawConn(id)
	cc.mu.RLock()
	streak := cc.bridgeErrorStreak
	cc.mu.RUnlock()
	if streak != 0 {
		t.Fatalf("bridge error streak = %d", streak)
	}
	smAssertFallbackState(t, s, id, 400, smStage, smOpenAIModel, "unknown_model")
}

// ---- limit key (T-B5.3, T-B5.7, moved to B3) ----

func TestLimitKeyWrittenOnStageAck(t *testing.T) {
	for _, status := range []string{types.SessionModelStatusApplied, types.SessionModelStatusPending} {
		t.Run(status, func(t *testing.T) {
			s, ts := smServer(t, nil)
			const id = "sm-lk-ack"
			smInsertClaw(t, s, id, smClawOpts{})
			smConnect(t, s, ts, id, true, smStatus(status))
			if out := smApplyReq(s, id, smStage, smOpenAIModel); out.Status != status {
				t.Fatalf("outcome = %+v", out)
			}
			// Written by the ack itself, before any heartbeat.
			if row := smRow(t, s, id); row.LimitKey.String != smOpenAIKey {
				t.Fatalf("limit_key = %+v, want %q", row.LimitKey, smOpenAIKey)
			}
			if out := smApplyReq(s, id, smStage, ""); out.Status != status {
				t.Fatalf("reset outcome = %+v", out)
			}
			if row := smRow(t, s, id); row.LimitKey.Valid {
				t.Fatalf("limit_key after a reset = %q, want NULL", row.LimitKey.String)
			}
		})
	}
	t.Run("fallback lifts a park held by the stage provider", func(t *testing.T) {
		s, ts := smServer(t, nil)
		const id = "sm-lk-park"
		smInsertClaw(t, s, id, smClawOpts{LimitKey: smOpenAIKey})
		smInsertLimitRecord(t, s, smOpenAIKey, time.Now().Add(time.Hour), false)
		smConnect(t, s, ts, id, true, smApply)
		if smRow(t, s, id).LimitedUntil == 0 {
			t.Fatal("claw not parked")
		}
		if out := smApplyReq(s, id, smStage, smOpenAIModel); out.Status != stageModelStatusFallback || out.Reason != stageModelReasonProviderLimited {
			t.Fatalf("outcome = %+v", out)
		}
		row := smRow(t, s, id)
		if row.LimitKey.Valid || row.LimitedUntil != 0 {
			t.Fatalf("row = %+v, want limit_key NULL and unparked", row)
		}
		cc := s.liveClawConn(id)
		cc.mu.RLock()
		parked := !cc.llmLimitedUntil.IsZero()
		cc.mu.RUnlock()
		if parked {
			t.Fatal("connection still parked")
		}
	})
	t.Run("drift: default provider identity is not the claw key", func(t *testing.T) {
		s, _ := smServer(t, nil)
		const id = "sm-lk-drift"
		smInsertClaw(t, s, id, smClawOpts{Providers: `["openai","anthropic"]`})
		if out := smApplyReq(s, id, smStage, "openai/gpt-5.4-mini"); out.Status != stageModelStatusFallback {
			t.Fatalf("outcome = %+v", out)
		}
		if row := smRow(t, s, id); row.LimitKey.String != smOpenAIKey {
			t.Fatalf("limit_key = %+v, want the default provider's identity %q", row.LimitKey, smOpenAIKey)
		}
	})
}

func TestPreflightProviderLimitedUsesSameIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		retryAt  time.Duration
		released bool
		keyID    string
		want     string
	}{
		{"active record", time.Hour, false, smOpenAIKey, stageModelStatusFallback},
		{"released record", time.Hour, true, smOpenAIKey, stageModelStatusApplied},
		{"expired record", -time.Minute, false, smOpenAIKey, stageModelStatusApplied},
		{"record on another key", time.Hour, false, "sm-other-key", stageModelStatusApplied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ts := smServer(t, nil)
			const id = "sm-preflight"
			smInsertClaw(t, s, id, smClawOpts{})
			smInsertLimitRecord(t, s, tc.keyID, time.Now().Add(tc.retryAt), tc.released)
			smConnect(t, s, ts, id, true, smApply)
			out := smApplyReq(s, id, smStage, smOpenAIModel)
			if out.Status != tc.want || (tc.want == stageModelStatusFallback && out.Reason != stageModelReasonProviderLimited) {
				t.Fatalf("outcome = %+v, want %s", out, tc.want)
			}
			// The park side resolves the same identity: moving the limit key onto
			// openai parks exactly when the preflight refused.
			// (An expired but unreleased record still parks until the latch
			// releases it; the preflight already ignores it.)
			if !s.setClawLimitProvider(s.liveClawConn(id), id, "openai") {
				t.Fatal("setClawLimitProvider(openai) refused")
			}
			if parked := smRow(t, s, id).LimitedUntil != 0; tc.retryAt > 0 && parked != (tc.want == stageModelStatusFallback) {
				t.Fatalf("park side parked=%v, preflight %s", parked, out.Status)
			}
		})
	}
}

// T-B3.24: no key value or key name in events, notices, stored state or logs.
func TestStageModelNoSecretsInEventsNoticesLogs(t *testing.T) {
	const sentinel, keyName = "sk-test-SENTINEL-1234", "sentinel-key-name"
	logs := smCaptureLog(t)
	cfg := &types.HubConfig{LLMKeys: types.LLMKeysList{
		{Name: smAnthropicKey, Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
		{Name: keyName, Provider: "openai", APIKey: sentinel},
	}}
	s, ts := smServer(t, cfg)
	const id = "sm-secrets"
	smInsertClaw(t, s, id, smClawOpts{})
	gatewayText := "provider returned HTTP 401 for " + keyName + " using " + sentinel + " Authorization: Bearer " + sentinel
	b := smConnect(t, s, ts, id, true, smSeq(smReject(gatewayText), smApply))
	if out := smApplyReq(s, id, smStage, smOpenAIModel); out.Status != stageModelStatusFallback {
		t.Fatalf("outcome = %+v", out)
	}
	// A bridge report carrying the secret too.
	row := smRow(t, s, id)
	smSetModelState(t, s, id, smOpenAIModel, row.Gen+1, smOpenAIModel)
	b.sendAck(types.SessionModelAck{Source: types.SessionModelSourceTurn, OK: true, FellBack: true, ErrorClass: "auth_failed",
		Generation: row.Gen + 1, Model: smOpenAIModel, Error: gatewayText})
	smEventually(t, func() bool { return len(smEventsWithStatus(t, s, id, "fallback")) == 2 }, "turn fallback event")
	b.settleReports()

	var stored []string
	for _, ev := range smEvents(t, s, id) {
		stored = append(stored, ev.Raw)
	}
	rows, err := s.db.Query(`SELECT content FROM messages WHERE claw_id=?`, id)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var c string
		_ = rows.Scan(&c)
		stored = append(stored, c)
	}
	rows.Close()
	stored = append(stored, smRow(t, s, id).Fallback, logs.String())
	for _, text := range stored {
		if strings.Contains(text, sentinel) || strings.Contains(text, keyName) {
			t.Fatalf("secret leaked into %.300q", text)
		}
	}
	falls := smEventsWithStatus(t, s, id, "fallback")
	if len(falls) != 2 || !strings.Contains(falls[0].str("error"), "provider returned HTTP 401") {
		t.Fatalf("fallback events = %+v", falls)
	}
}

// T-B3.23: one canonical detail schema and a closed status vocabulary.
func TestModelSelectedEventVocabulary(t *testing.T) {
	s, ts := smServer(t, nil)
	const id = "sm-vocab"
	smInsertClaw(t, s, id, smClawOpts{Desired: smOpenAIModel, Gen: 10})
	b := smConnect(t, s, ts, id, true, smApply)
	smWaitEvents(t, s, id, 1)                         // register resent
	smApplyReq(s, id, smStage, smHaikuModel)          // stage applied
	smApplyReq(s, id, smStage, smHaikuModel)          // stage applied again: second event
	smApplyReq(s, id, "other-stage", smHaikuModel)    // superseded
	smApplyReq(s, id, smStage, "openai/gpt-5.4-mini") // fallback not_seeded
	b.setReply(smStatus(types.SessionModelStatusPending))
	smApplyReq(s, id, smStage, smOpenAIModel) // pending
	row := smRow(t, s, id)
	smSetModelState(t, s, id, smOpenAIModel, row.Gen, "")
	b.sendAck(types.SessionModelAck{Source: types.SessionModelSourceReapply, OK: true, Status: "reapplied", Generation: row.Gen})
	b.settleReports() // reapplied
	b.sendAck(types.SessionModelAck{Source: types.SessionModelSourceTurn, OK: true, FellBack: true, ErrorClass: "model_not_found", Generation: row.Gen})
	b.settleReports() // turn fallback
	unlock, _ := s.lockStageModel(context.Background(), id)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	s.applyStageModel(ctx, stageModelRequest{ClawID: id, StageID: smStage, Model: smOpenAIModel}) // unconfirmed
	cancel()
	unlock()
	b.close()
	smEventually(t, func() bool { return s.liveClawConn(id) == nil }, "connection gone")
	smApplyReq(s, id, smStage, smHaikuModel) // deferred

	allowed := map[string]map[string]bool{
		"stage":    {"applied": true, "pending": true, "unchanged": true, "superseded": true, "deferred": true, "unconfirmed": true, "fallback": true},
		"register": {"resent": true, "fallback": true},
		"reapply":  {"reapplied": true, "fallback": true},
		"turn":     {"fallback": true},
	}
	required := []string{"origin", "stage_id", "requested_model", "previous_model", "applied_model", "generation", "status", "fallback_reason", "error"}
	optional := map[string]bool{"resolved_model": true, "error_class": true, "bridge_model": true, "schemaVersion": true}
	seen := map[string]int{}
	for _, ev := range smEvents(t, s, id) {
		if ev.Source != "hub" {
			t.Errorf("source = %q", ev.Source)
		}
		for _, k := range required {
			if _, ok := ev.Detail[k]; !ok {
				t.Errorf("event lacks %q: %s", k, ev.Raw)
			}
		}
		for k, v := range ev.Detail {
			if slices.Contains(required, k) {
				continue
			}
			if !optional[k] {
				t.Errorf("unexpected key %q: %s", k, ev.Raw)
			}
			if str, ok := v.(string); ok && str == "" {
				t.Errorf("optional key %q present but empty: %s", k, ev.Raw)
			}
		}
		origin, status, reason := ev.str("origin"), ev.str("status"), ev.str("fallback_reason")
		if !allowed[origin][status] {
			t.Errorf("status %q not allowed for origin %q", status, origin)
		}
		switch status {
		case "fallback":
			if reason == "" {
				t.Errorf("fallback without reason: %s", ev.Raw)
			}
		case "unconfirmed":
			if reason != "lock_timeout" {
				t.Errorf("unconfirmed reason = %q", reason)
			}
		default:
			if reason != "" {
				t.Errorf("fallback_reason on %s: %s", status, ev.Raw)
			}
		}
		if utf8.RuneCountInString(ev.str("error")) > 300 {
			t.Errorf("error longer than 300 runes")
		}
		seen[origin+"/"+status]++
	}
	for _, want := range []string{"register/resent", "stage/applied", "stage/superseded", "stage/fallback", "stage/pending", "reapply/reapplied", "turn/fallback", "stage/unconfirmed", "stage/deferred"} {
		if seen[want] == 0 {
			t.Errorf("no %s event; seen %v", want, seen)
		}
	}
	if seen["stage/applied"] != 2 {
		t.Errorf("two identical applied outcomes -> %d events, want 2", seen["stage/applied"])
	}
}
