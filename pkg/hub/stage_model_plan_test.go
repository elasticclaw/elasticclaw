package hub

import (
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// smSnap is the standard claw's planner snapshot (04 §4): Anthropic initial,
// openai registered with a key, both stage ids seeded, a capable bridge.
func smSnap(mut func(*clawModelSnapshot)) clawModelSnapshot {
	snap := clawModelSnapshot{
		StageModels:      []string{smHaikuModel, smOpenAIModel},
		Providers:        []string{"anthropic", "openai"},
		InitialProvider:  "anthropic",
		KeyStatus:        map[string]providerKeyStatus{"anthropic": providerKeyOK, "openai": providerKeyOK},
		Registered:       map[string]bool{"anthropic": true, "openai": true},
		LimitedProviders: map[string]bool{},
		Connected:        true,
		HasCapability:    true,
	}
	if mut != nil {
		mut(&snap)
	}
	return snap
}

// T-B3.1: the pure decision table, first failing check wins.
func TestPlanStageSwitch(t *testing.T) {
	send := func(target string) switchPlan { return switchPlan{Kind: planSend, Target: target} }
	fallback := func(reason string) switchPlan { return switchPlan{Kind: planFallback, Reason: reason} }
	for _, tc := range []struct {
		row   string
		model string
		snap  clawModelSnapshot
		want  switchPlan
	}{
		{"a reset, never switched, old bridge", "", smSnap(func(s *clawModelSnapshot) { s.HasCapability = false }), switchPlan{Kind: planNoop}},
		{"b reset, default, capable", "", smSnap(func(s *clawModelSnapshot) { s.DesiredModel = "default" }), send("default")},
		{"c reset from a model", "", smSnap(func(s *clawModelSnapshot) { s.DesiredModel = smOpenAIModel }), send("default")},
		{"d reset from a model, old bridge", "", smSnap(func(s *clawModelSnapshot) { s.DesiredModel, s.HasCapability = smOpenAIModel, false }), fallback("bridge_lacks_capability")},
		{"d' reset, default, old bridge", "", smSnap(func(s *clawModelSnapshot) { s.DesiredModel, s.HasCapability = "default", false }), switchPlan{Kind: planNoop}},
		{"e bad format", "openai/gpt$(id)", smSnap(nil), fallback("invalid_model")},
		{"e' padded id", " openai/gpt-5.5", smSnap(nil), fallback("invalid_model")},
		{"e'' codex runtime", "codex/gpt-5.5", smSnap(nil), fallback("invalid_model")},
		{"f provider not in claw", smOpenAIModel, smSnap(func(s *clawModelSnapshot) { s.Providers = []string{"anthropic"} }), fallback("provider_not_in_claw")},
		{"g no key", "fireworks/accounts/fireworks/models/x", smSnap(func(s *clawModelSnapshot) {
			s.Providers = append(s.Providers, "fireworks")
			s.KeyStatus["fireworks"] = providerKeyNone
			s.StageModels = append(s.StageModels, "fireworks/accounts/fireworks/models/x")
		}), fallback("no_key")},
		{"h provider not registered", "grok/grok-4", smSnap(func(s *clawModelSnapshot) {
			s.Providers = append(s.Providers, "grok")
			s.KeyStatus["grok"] = providerKeyOK
			s.StageModels = append(s.StageModels, "grok/grok-4")
		}), fallback("provider_not_registered")},
		{"i not seeded", "openai/gpt-5.4-mini", smSnap(nil), fallback("not_seeded")},
		{"i' anthropic id not seeded", "anthropic/claude-opus-4-1", smSnap(nil), fallback("not_seeded")},
		{"j provider limited", smOpenAIModel, smSnap(func(s *clawModelSnapshot) { s.LimitedProviders["openai"] = true }), fallback("provider_limited")},
		{"k connected without capability", smOpenAIModel, smSnap(func(s *clawModelSnapshot) { s.HasCapability = false }), fallback("bridge_lacks_capability")},
		{"l not connected", smOpenAIModel, smSnap(func(s *clawModelSnapshot) { s.Connected, s.HasCapability = false, false }), send(smOpenAIModel)},
		{"l' reset not connected", "", smSnap(func(s *clawModelSnapshot) { s.Connected, s.HasCapability, s.DesiredModel = false, false, smOpenAIModel }), send("default")},
		{"m everything ok", smOpenAIModel, smSnap(nil), send(smOpenAIModel)},
		{"n not in set beats no key and limited", "fireworks/accounts/fireworks/models/x", smSnap(func(s *clawModelSnapshot) {
			s.KeyStatus["fireworks"] = providerKeyNone
			s.LimitedProviders["fireworks"] = true
		}), fallback("provider_not_in_claw")},
		{"o not seeded beats limited", "openai/gpt-5.4-mini", smSnap(func(s *clawModelSnapshot) { s.LimitedProviders["openai"] = true }), fallback("not_seeded")},
		{"p initial provider, released record", smHaikuModel, smSnap(nil), send(smHaikuModel)},
		{"q reset, never switched, capable", "", smSnap(nil), send("default")},
		{"r initial provider whose key has no API key", smHaikuModel, smSnap(func(s *clawModelSnapshot) { s.KeyStatus["anthropic"] = providerKeyNoAPIKey }), send(smHaikuModel)},
		{"s extra provider whose key has no API key", smOpenAIModel, smSnap(func(s *clawModelSnapshot) { s.KeyStatus["openai"] = providerKeyNoAPIKey }), fallback("no_key")},
		{"s' extra provider without a key status", smOpenAIModel, smSnap(func(s *clawModelSnapshot) { delete(s.KeyStatus, "openai") }), fallback("no_key")},
	} {
		t.Run(tc.row, func(t *testing.T) {
			got := planStageSwitch(stageModelRequest{ClawID: "c", StageID: smStage, Model: tc.model}, tc.snap)
			if got != tc.want {
				t.Fatalf("plan = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// T-B3.1 through the real snapshot: the inputs read from the claw row, the
// hub config and the limit records give the same decisions.
func TestPlanStageSwitchFromClawSnapshot(t *testing.T) {
	severalKeys := &types.HubConfig{LLMKeys: types.LLMKeysList{
		{Name: smAnthropicKey, Provider: "anthropic", APIKey: "sk-test-anthropic", Default: true},
		{Name: "sm-anthropic-2", Provider: "anthropic", APIKey: "sk-test-anthropic"},
		{Name: "sm-openai-a", Provider: "openai", APIKey: "sk-test-openai"},
		{Name: "sm-openai-b", Provider: "openai", APIKey: "sk-test-openai"},
	}}
	for _, tc := range []struct {
		name   string
		cfg    *types.HubConfig
		opts   smClawOpts
		model  string
		limit  func(t *testing.T, s *Server)
		want   planKind
		reason string
	}{
		{name: "standard openai", model: smOpenAIModel, want: planSend},
		{name: "standard haiku", model: smHaikuModel, want: planSend},
		{name: "provider not in claw", opts: smClawOpts{Providers: `["anthropic"]`}, model: smOpenAIModel, want: planFallback, reason: "provider_not_in_claw"},
		{name: "fireworks without key", opts: smClawOpts{Providers: `["anthropic","openai","fireworks"]`, StageModels: `["fireworks/accounts/fireworks/models/x"]`},
			model: "fireworks/accounts/fireworks/models/x", want: planFallback, reason: "no_key"},
		{name: "grok with key not registered", opts: smClawOpts{Providers: `["anthropic","openai","grok"]`, StageModels: `["grok/grok-4"]`},
			model: "grok/grok-4", want: planFallback, reason: "provider_not_registered"},
		{name: "openai limited", model: smOpenAIModel, want: planFallback, reason: "provider_limited",
			limit: func(t *testing.T, s *Server) {
				smInsertLimitRecord(t, s, smOpenAIKey, time.Now().Add(time.Hour), false)
			}},
		{name: "anthropic released record", model: smHaikuModel, want: planSend,
			limit: func(t *testing.T, s *Server) {
				smInsertLimitRecord(t, s, smAnthropicKey, time.Now().Add(time.Hour), true)
			}},
		{name: "several initial provider keys", cfg: severalKeys, model: smHaikuModel, want: planSend},
		{name: "several extra provider keys use the exported first", cfg: severalKeys, model: smOpenAIModel, want: planSend},
		{name: "not seeded", opts: smClawOpts{StageModels: `["` + smHaikuModel + `"]`}, model: smOpenAIModel, want: planFallback, reason: "not_seeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := smServer(t, tc.cfg)
			const id = "sm-plan-snapshot"
			smInsertClaw(t, s, id, tc.opts)
			if tc.limit != nil {
				tc.limit(t, s)
			}
			row, err := s.loadClawModelRow(id)
			if err != nil {
				t.Fatal(err)
			}
			got := planStageSwitch(stageModelRequest{ClawID: id, StageID: smStage, Model: tc.model}, s.loadClawModelSnapshot(id, row))
			if got.Kind != tc.want || got.Reason != tc.reason {
				t.Fatalf("plan = %+v, want kind %d reason %q", got, tc.want, tc.reason)
			}
		})
	}
}

// B3.13: generations are max(now, stored+1), above a sane bridge generation.
func TestNextStageModelGeneration(t *testing.T) {
	const nowNS = int64(1_800_000_000_000_000_000)
	day := int64(24 * time.Hour)
	for _, tc := range []struct {
		name                 string
		stored, bridge, want int64
	}{
		{"clock ahead of stored", 5, 0, nowNS},
		{"stored ahead of clock", nowNS + 10, 0, nowNS + 11},
		{"bridge ahead", 5, nowNS + 100, nowNS + 101},
		{"bridge exactly at the horizon", 5, nowNS + day, nowNS + day + 1},
		{"bridge past the horizon ignored", 5, nowNS + day + 1, nowNS},
		{"bridge behind", nowNS + 10, nowNS - 1, nowNS + 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextStageModelGeneration(nowNS, tc.stored, tc.bridge); got != tc.want {
				t.Fatalf("nextStageModelGeneration(%d, %d) = %d, want %d", tc.stored, tc.bridge, got, tc.want)
			}
		})
	}
}
