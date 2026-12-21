package types

import "strings"

// CapabilitySessionModel is the bridge registration capability advertising
// support for session_model / session_model_ack.
const CapabilitySessionModel = "session.model"

// Session model error classes reported in SessionModelAck.ErrorClass.
const (
	// SessionModelErrorPatchRejected is any gateway res error on
	// sessions.patch; it is never matched from text.
	SessionModelErrorPatchRejected = "patch_rejected"
	SessionModelErrorUnknownModel  = "unknown_model"
	SessionModelErrorModelNotFound = "model_not_found"
	SessionModelErrorMissingAuth   = "missing_auth"
	SessionModelErrorAuthFailed    = "auth_failed"
)

// sessionModelErrorPhrases are lower-cased substrings of OpenClaw 2026.9.4
// turn errors that mean the selected model cannot be used. They name no
// provider; attribution comes from probing only the first turn after a
// non-null patch.
var sessionModelErrorPhrases = []struct {
	phrase string
	class  string
}{
	{"unknown model:", SessionModelErrorUnknownModel},
	{"model was not found", SessionModelErrorModelNotFound},
	{"missing-provider-auth", SessionModelErrorMissingAuth},
	{"no api key found for provider", SessionModelErrorMissingAuth},
	{"provider returned http 401", SessionModelErrorAuthFailed},
}

// ClassifySessionModelError reports whether a turn error means the selected
// model cannot be used. ok=false for usage limits (ParseLLMUsageLimit wins),
// 429/5xx, timeouts, transport and any other text: those are never fallback
// triggers.
func ClassifySessionModelError(text string) (class string, ok bool) {
	if _, limited := ParseLLMUsageLimit(text); limited {
		return "", false
	}
	lower := strings.ToLower(text)
	for _, candidate := range sessionModelErrorPhrases {
		if strings.Contains(lower, candidate.phrase) {
			return candidate.class, true
		}
	}
	return "", false
}
