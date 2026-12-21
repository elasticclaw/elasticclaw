package types

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"
)

// jsonKeys returns the sorted top-level keys of v's JSON encoding.
func jsonKeys(t *testing.T, v interface{}) (map[string]json.RawMessage, []string) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return fields, keys
}

func TestSessionModelWireShapes(t *testing.T) {
	t.Run("reset marshals model null", func(t *testing.T) {
		fields, keys := jsonKeys(t, SessionModelPayload{RequestID: "req-1", Generation: 42})
		if got := string(fields["model"]); got != "null" {
			t.Fatalf("model = %s, want null (a reset must be explicit on the wire)", got)
		}
		if want := []string{"generation", "model", "request_id"}; !reflect.DeepEqual(keys, want) {
			t.Fatalf("keys = %v, want %v (empty stage_id omitted)", keys, want)
		}
	})

	t.Run("stage model with stage id", func(t *testing.T) {
		model := "openai/gpt-5.5"
		fields, keys := jsonKeys(t, SessionModelPayload{RequestID: "req-2", Model: &model, Generation: 1767225600000000000, StageID: "research"})
		if want := []string{"generation", "model", "request_id", "stage_id"}; !reflect.DeepEqual(keys, want) {
			t.Fatalf("keys = %v, want %v", keys, want)
		}
		if string(fields["model"]) != `"openai/gpt-5.5"` || string(fields["stage_id"]) != `"research"` ||
			string(fields["generation"]) != "1767225600000000000" || string(fields["request_id"]) != `"req-2"` {
			t.Fatalf("fields = %s", mustMarshal(t, fields))
		}
		var back SessionModelPayload
		if err := json.Unmarshal(mustMarshal(t, fields), &back); err != nil {
			t.Fatal(err)
		}
		if back.Model == nil || *back.Model != model || back.Generation != 1767225600000000000 {
			t.Fatalf("round trip = %+v", back)
		}
	})

	t.Run("null model decodes as reset", func(t *testing.T) {
		var p SessionModelPayload
		if err := json.Unmarshal([]byte(`{"request_id":"r","model":null,"generation":7}`), &p); err != nil {
			t.Fatal(err)
		}
		if p.Model != nil || p.Generation != 7 {
			t.Fatalf("decoded = %+v, want nil model at generation 7", p)
		}
	})

	t.Run("ack round trip for every source", func(t *testing.T) {
		for _, ack := range []SessionModelAck{
			{RequestID: "req-1", Source: SessionModelSourceRequest, Generation: 3, OK: true, Status: SessionModelStatusPending, Model: "openai/gpt-5.5"},
			{Source: SessionModelSourceReapply, Generation: 4, Status: SessionModelStatusFellBack, FellBack: true,
				ErrorClass: SessionModelErrorPatchRejected, Model: "openai/gpt-4o", Error: "invalid model"},
			{Source: SessionModelSourceTurn, Generation: 5, Transient: true, ErrorClass: SessionModelErrorUnknownModel,
				Model: "openai/gpt-4o", Error: "Unknown model: openai/gpt-4o"},
		} {
			fields, _ := jsonKeys(t, ack)
			for key, want := range map[string]string{
				"source": `"` + ack.Source + `"`, "generation": mustString(t, ack.Generation), "ok": mustString(t, ack.OK),
			} {
				if string(fields[key]) != want {
					t.Fatalf("%s: %s = %s, want %s", ack.Source, key, fields[key], want)
				}
			}
			var back SessionModelAck
			if err := json.Unmarshal(mustMarshal(t, ack), &back); err != nil {
				t.Fatal(err)
			}
			if back != ack {
				t.Fatalf("round trip = %+v, want %+v", back, ack)
			}
		}
	})

	t.Run("ack wire keys are snake case", func(t *testing.T) {
		_, keys := jsonKeys(t, SessionModelAck{RequestID: "r", Source: SessionModelSourceTurn, Generation: 1, OK: true,
			Status: SessionModelStatusFellBack, Transient: true, FellBack: true, ErrorClass: SessionModelErrorAuthFailed, Model: "m", Error: "e"})
		want := []string{"error", "error_class", "fell_back", "generation", "model", "ok", "request_id", "source", "status", "transient"}
		if !reflect.DeepEqual(keys, want) {
			t.Fatalf("keys = %v, want %v", keys, want)
		}
	})

	t.Run("empty optional ack fields are omitted", func(t *testing.T) {
		fields, keys := jsonKeys(t, SessionModelAck{Source: SessionModelSourceReapply, Generation: 9})
		if want := []string{"generation", "ok", "source"}; !reflect.DeepEqual(keys, want) {
			t.Fatalf("keys = %v, want %v", keys, want)
		}
		if string(fields["ok"]) != "false" {
			t.Fatalf("ok = %s, want an explicit false", fields["ok"])
		}
	})
}

func mustMarshal(t *testing.T, v interface{}) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mustString(t *testing.T, v interface{}) string { return string(mustMarshal(t, v)) }

// Spike texts, verbatim from OpenClaw 2026.9.4 (spike MB5 and the EX-3
// re-verification on the Stage A bootstrap).
const (
	spikeUnknownModelNonexistent = "Unknown model: openai/nonexistent-model-x"
	spikeUnknownModelGPT4o       = "Unknown model: openai/gpt-4o"
	spikeUnknownModelGateway     = "[gateway] agent turn error: Unknown model: openai/gpt-4o"
	spikeModelNotFound           = "The selected model was not found by the provider. Check the model id or choose a different model."
	spikeMissingAuth             = `No API key found for provider "google". Auth store: /home/agent/.openclaw/agents/main/agent | missing-provider-auth`
	spikeAuthFailed              = "provider returned HTTP 401"
)

func TestClassifySessionModelError(t *testing.T) {
	matches := []struct {
		text  string
		class string
	}{
		{spikeUnknownModelNonexistent, SessionModelErrorUnknownModel},
		{spikeUnknownModelGPT4o, SessionModelErrorUnknownModel},
		{spikeUnknownModelGateway, SessionModelErrorUnknownModel},
		{"UNKNOWN MODEL: OPENAI/GPT-4O", SessionModelErrorUnknownModel},
		{spikeModelNotFound, SessionModelErrorModelNotFound},
		{spikeMissingAuth, SessionModelErrorMissingAuth},
		{`No API key found for provider "google".`, SessionModelErrorMissingAuth},
		{"missing-provider-auth", SessionModelErrorMissingAuth},
		{spikeAuthFailed, SessionModelErrorAuthFailed},
		{"sessions.send failed: Provider returned HTTP 401: invalid x-api-key", SessionModelErrorAuthFailed},
	}
	for _, tc := range matches {
		class, ok := ClassifySessionModelError(tc.text)
		if !ok || class != tc.class {
			t.Errorf("ClassifySessionModelError(%q) = (%q, %v), want (%q, true)", tc.text, class, ok, tc.class)
		}
	}

	// Positive fixtures of TestParseLLMUsageLimit: a usage limit always wins
	// (P6: provider outages and limits are never fallback triggers).
	usageLimits := []string{
		"LLM request rejected: You have reached your specified API usage limits. You will regain access on 2026-09-01 at 00:00 UTC.",
		"You have reached your specified API usage limits. You will regain access on 2026-09-01 at 06:30:45 UTC",
		"You have reached your specified API usage limits. You will regain access on 2026-09-01 UTC",
		"You have reached your specified API usage limits. You will regain access on 2026-09-01 at 00:00 PST",
		"LLM request rejected: You have reached your specified API usage limits.",
		"LLM request rejected: Your credit balance is too low to access the Anthropic API.",
		"gateway: LLM REQUEST REJECTED: you have REACHED YOUR SPECIFIED API USAGE LIMITS. You will regain access on 2026-09-01 at 00:00 utc.",
	}
	never := []string{
		"HTTP 429", "429 Too Many Requests", "rate limit exceeded", "HTTP 500", "502 Bad Gateway",
		"503 Service Unavailable", "overloaded_error", "529", "context deadline exceeded", "timeout",
		"gateway_disconnected", "Connection error.", "ECONNREFUSED",
		// Patch-time rejections are patch_rejected by origin, never by text.
		"invalid model: openai/", `sessions.patch failed: model "openai/gpt-5.5" requires agent harness "codex"`,
		"401", "HTTP 401 Unauthorized",
		// The OpenAI billing error is runtime-outage-like (findings EX-3).
		"OpenAI returned a billing error: You exceeded your current quota",
		"",
	}
	for _, limit := range usageLimits {
		never = append(never, limit, limit+" "+spikeUnknownModelGPT4o, spikeUnknownModelGPT4o+"; "+limit)
	}
	for _, text := range never {
		if class, ok := ClassifySessionModelError(text); ok || class != "" {
			t.Errorf("ClassifySessionModelError(%q) = (%q, %v), want no match", text, class, ok)
		}
	}
}
