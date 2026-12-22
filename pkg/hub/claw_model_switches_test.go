package hub

import (
	"net/http"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// The claw card timeline lists real switches, newest first, capped, and
// leaves out the statuses that are not a visible change.
func TestClawModelSwitchesTimeline(t *testing.T) {
	s := lpServer(t, nil)
	const claw = "cms-claw"
	ccmInsertClaw(t, s, claw, "starting", ccmDefaultModel, stageModelDefault, "")
	if _, _, err := s.ensureTaskRunForClaw(claw, TaskRunStart{RunKind: taskRunKindPRTask, OwnerType: taskRunOwnerFactory, AnalyticsEnabled: true, RequiresPR: true}); err != nil {
		t.Fatalf("ensure task run: %v", err)
	}
	// Events take now() in milliseconds; a pause keeps their order unambiguous.
	rec := func(ev modelSelectedEvent) {
		s.recordModelSelected(claw, ev)
		time.Sleep(3 * time.Millisecond)
	}
	rec(modelSelectedEvent{Origin: stageModelOriginStage, StageID: "work", Requested: "openai/gpt-5.5", Generation: 1, Status: stageModelStatusDeferred})
	rec(modelSelectedEvent{Origin: stageModelOriginRegister, Requested: "openai/gpt-5.5", Generation: 1, Status: stageModelStatusResent})
	rec(modelSelectedEvent{Origin: stageModelOriginStage, StageID: "work", Requested: "openai/gpt-5.5", Applied: "openai/gpt-5.5", Generation: 2, Status: stageModelStatusApplied})
	rec(modelSelectedEvent{Origin: stageModelOriginStage, StageID: "plan", Requested: "openai/gpt-5.5", Previous: "openai/gpt-5.5", Generation: 3, Status: stageModelStatusUnchanged})
	rec(modelSelectedEvent{Origin: stageModelOriginStage, StageID: "review", Requested: "anthropic/claude-haiku-4-5", Previous: "openai/gpt-5.5", Applied: "anthropic/claude-haiku-4-5", Generation: 4, Status: stageModelStatusApplied})
	rec(modelSelectedEvent{Origin: stageModelOriginTurn, StageID: "wrap", Requested: "openai/gpt-4o", Previous: "anthropic/claude-haiku-4-5", Generation: 5, Status: stageModelStatusFallback, FallbackReason: "unknown_model"})

	got := s.clawModelSwitches(claw)
	var want = []struct{ stage, status, requested string }{
		{"wrap", stageModelStatusFallback, "openai/gpt-4o"},
		{"review", stageModelStatusApplied, "anthropic/claude-haiku-4-5"},
		{"work", stageModelStatusApplied, "openai/gpt-5.5"},
		{"work", stageModelStatusDeferred, "openai/gpt-5.5"},
	}
	if len(got) != len(want) {
		t.Fatalf("clawModelSwitches = %+v, want %d entries (resent and unchanged skipped)", got, len(want))
	}
	for i, w := range want {
		if got[i].StageID != w.stage || got[i].Status != w.status || got[i].Requested != w.requested {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], w)
		}
	}
	if got[0].FallbackReason != "unknown_model" || got[0].Previous != "anthropic/claude-haiku-4-5" {
		t.Errorf("fallback entry = %+v, want reason unknown_model and previous haiku", got[0])
	}

	for i := 0; i < clawModelSwitchLimit+2; i++ {
		rec(modelSelectedEvent{Origin: stageModelOriginStage, StageID: "loop", Requested: "openai/gpt-5.5", Generation: int64(10 + i), Status: stageModelStatusApplied})
	}
	if got := s.clawModelSwitches(claw); len(got) != clawModelSwitchLimit {
		t.Errorf("got %d entries, want the %d newest", len(got), clawModelSwitchLimit)
	}

	rec2 := lpServe(t, s, http.MethodGet, "/api/claws", "")
	var list []types.Claw = lpDecode[[]types.Claw](t, rec2)
	if len(list) != 1 || len(list[0].ModelSwitches) != clawModelSwitchLimit || list[0].ModelSwitches[0].StageID != "loop" {
		t.Errorf("GET /api/claws model_switches = %+v, want the %d newest", list, clawModelSwitchLimit)
	}
	if none := s.clawModelSwitches("no-such-claw"); none != nil {
		t.Errorf("unknown claw = %+v, want nil", none)
	}
}
