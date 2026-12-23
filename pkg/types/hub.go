package types

import (
	"encoding/json"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Claw represents an agent instance registered with the hub.
type Claw struct {
	ID                  string         `json:"id" db:"id"`
	TenantID            string         `json:"tenant_id" db:"tenant_id"`
	Name                string         `json:"name" db:"name"`
	Template            string         `json:"template" db:"template"`
	Provider            string         `json:"provider,omitempty" db:"provider"`
	ProviderID          string         `json:"provider_id,omitempty" db:"provider_id"`
	Status              InstanceStatus `json:"status" db:"status"`
	LastSeen            time.Time      `json:"last_seen" db:"last_seen"`
	CreatedAt           time.Time      `json:"created_at" db:"created_at"`
	ContextUsage        int            `json:"context_usage"`
	OpenPRCount         int            `json:"open_pr_count"`
	BootstrapStatus     string         `json:"bootstrap_status,omitempty"`
	BootstrapDiagnostic string         `json:"bootstrap_diagnostic,omitempty"`
	GitHubIssueID       string         `json:"github_issue_id,omitempty"`
	GitHubIssueURL      string         `json:"github_issue_url,omitempty"`
	Tags                []string       `json:"tags,omitempty"`
	Color               string         `json:"color,omitempty"`
	SSHHost             string         `json:"ssh_host,omitempty"`
	SSHPort             int            `json:"ssh_port,omitempty"`
	SSHUser             string         `json:"ssh_user,omitempty"`
	// LLMLimitedUntil is set while this agent's model provider is out of
	// allowance, and carries the instant access returns. The dashboard shows
	// it on the agent itself: a fleet-wide badge tells an operator something
	// is wrong somewhere, but the question they actually have is "why is THIS
	// agent silent", and it has to be answerable without opening the chat.
	LLMLimitedUntil *time.Time `json:"llm_limited_until,omitempty"`
	// LLMProviders is the claw's model provider set: the initial provider
	// first, then the providers of its workflow stage models.
	LLMProviders []string `json:"llm_providers,omitempty"`
	// LimitedProviders lists every provider of the claw whose key is out of
	// allowance. Only an Active entry pauses the claw (LLMLimitedUntil).
	LimitedProviders []ClawLimitedProvider `json:"limited_providers,omitempty"`
	// CurrentModel is the model the claw's session runs on: the last
	// heartbeat model while connected, else the confirmed stage model, with
	// the default resolved to the claw's default model.
	CurrentModel string `json:"current_model,omitempty"`
	// ModelFallback is set while the session is on the default because a
	// stage model could not be used; the next successful switch clears it.
	ModelFallback *ClawModelFallback `json:"model_fallback,omitempty"`
	// ModelSwitches is the claw's most recent stage model switches, newest
	// first, from its task run's model_selected events.
	ModelSwitches []ClawModelSwitch `json:"model_switches,omitempty"`
}

// ClawModelSwitch is one stage model switch shown on the claw card. Model
// ids are provider-qualified, or "default" for the claw's default model.
type ClawModelSwitch struct {
	At             time.Time `json:"at"`
	StageID        string    `json:"stage_id,omitempty"`
	Previous       string    `json:"previous"`
	Requested      string    `json:"requested"`
	Status         string    `json:"status"` // applied | reapplied | fallback | pending | deferred
	FallbackReason string    `json:"fallback_reason,omitempty"`
}

// ClawModelFallback is the last stage model fallback of a claw
// (claws.model_fallback). It carries model ids and a reason only.
type ClawModelFallback struct {
	Requested string    `json:"requested"`
	Reason    string    `json:"reason"`
	StageID   string    `json:"stage_id,omitempty"` // the stage that requested the model, when known
	At        time.Time `json:"at"`
}

// ClawLimitedProvider is one provider of a claw with an active usage limit.
// It deliberately carries no key id, provider message or detecting claw.
type ClawLimitedProvider struct {
	Provider string     `json:"provider"`
	RetryAt  *time.Time `json:"retry_at,omitempty"`
	Reason   string     `json:"reason,omitempty"` // LLMLimitUsage | LLMLimitCredit
	Active   bool       `json:"active"`           // true = this limit pauses the claw (llm_limited_until)
}

// HubMessage is a message exchanged between a claw and a user.
type HubMessage struct {
	ID        string    `json:"id" db:"id"`
	ClawID    string    `json:"claw_id" db:"claw_id"`
	TenantID  string    `json:"tenant_id" db:"tenant_id"`
	Role      string    `json:"role" db:"role"` // "user" | "claw"
	Content   string    `json:"content" db:"content"`
	Format    string    `json:"format,omitempty" db:"format"` // "pre" = preserve whitespace
	UserLogin *string   `json:"user_login,omitempty" db:"user_login"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
}

// WorkflowEffectFormatPrefix marks synthetic workflow v2 run-log messages that
// carry a WorkflowEffectEvent payload. The hub merges effect and agent-task
// lifecycle lines into run logs with Format "workflow:effect:<json>" so CLI and
// UI consumers can render command output, receipts, and task detail.
const WorkflowEffectFormatPrefix = "workflow:effect:"

// Workflow effect event phases, the lifecycle points a run-log line can mark.
// Emitters must use these constants; the web parser validates against the
// same set (derived from its WorkflowEffectEvent["phase"] union).
const (
	WorkflowEffectPhasePlanned    = "planned"
	WorkflowEffectPhaseStarted    = "started"
	WorkflowEffectPhaseDispatched = "dispatched"
	WorkflowEffectPhaseFinished   = "finished"
	WorkflowEffectPhaseAssigned   = "assigned"
)

// WorkflowEffectEvent describes one effect or agent-task lifecycle point for a
// workflow v2 run, embedded in run-log messages behind
// WorkflowEffectFormatPrefix. Phase is one of the WorkflowEffectPhase*
// constants: dispatched marks that a durable task was handed off (correlated
// by TaskID) — the authoritative completion arrives as a separate finished
// line; receipts contribute ExitCode/Succeeded/Stdout/Stderr/Error.
type WorkflowEffectEvent struct {
	Kind           string `json:"kind"`
	Phase          string `json:"phase"`
	Status         string `json:"status,omitempty"`
	Attempt        int    `json:"attempt,omitempty"`
	DefinitionPath string `json:"definition_path,omitempty"`
	Command        string `json:"command,omitempty"`
	TaskID         string `json:"task_id,omitempty"`
	ExitCode       *int   `json:"exit_code,omitempty"`
	Succeeded      *bool  `json:"succeeded,omitempty"`
	Stdout         string `json:"stdout,omitempty"`
	Stderr         string `json:"stderr,omitempty"`
	Error          string `json:"error,omitempty"`
	Instructions   string `json:"instructions,omitempty"`
	TerminalReason string `json:"terminal_reason,omitempty"`
}

// ParseWorkflowEffectFormat decodes a "workflow:effect:<json>" log format. It
// returns false for other formats or malformed payloads.
func ParseWorkflowEffectFormat(format string) (WorkflowEffectEvent, bool) {
	if !strings.HasPrefix(format, WorkflowEffectFormatPrefix) {
		return WorkflowEffectEvent{}, false
	}
	var event WorkflowEffectEvent
	if err := json.Unmarshal([]byte(strings.TrimPrefix(format, WorkflowEffectFormatPrefix)), &event); err != nil {
		return WorkflowEffectEvent{}, false
	}
	return event, true
}

// WSMessage is the WebSocket envelope for hub<->claw and hub<->browser comms.
//
// File-transfer message types (new):
//   - "file"          hub → claw     FilePayload
//   - "file_ack"      claw → hub     FileAck
//   - "file_read"     hub → claw     {request_id, path}
//   - "file_read_resp" claw → hub    FileReadResp
//   - "nudge"         hub → claw     {claw_id, content} — mid-turn watchdog nudge
//
// Session model switching:
//   - "session_model"     hub → claw  SessionModelPayload
//   - "session_model_ack" claw → hub  SessionModelAck
type WSMessage struct {
	Type    string      `json:"type"`
	Payload interface{} `json:"payload,omitempty"`
}

// FileAck is the claw-bridge's response after writing an uploaded file.
type FileAck struct {
	RequestID string `json:"request_id"`
	Path      string `json:"path"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
}

// FileReadResp carries the bytes of a previously-uploaded file back to the
// hub so the browser can render previews in chat history.
type FileReadResp struct {
	RequestID string `json:"request_id"`
	OK        bool   `json:"ok"`
	Data      string `json:"data,omitempty"` // base64
	Error     string `json:"error,omitempty"`
}

// SessionRecoveryEdge is the optional payload of session_rotated and
// session_preserved edges. Old bridges may send only a session_key or no payload;
// old hubs ignore the added fields.
type SessionRecoveryEdge struct {
	InterruptedMessageID string         `json:"interrupted_message_id,omitempty"`
	SessionKey           string         `json:"session_key,omitempty"`
	PreviousSessionKey   string         `json:"previous_session_key,omitempty"`
	Reason               string         `json:"reason,omitempty"`
	TranscriptPath       string         `json:"transcript_path,omitempty"`
	Digest               *SessionDigest `json:"digest,omitempty"`
}

type SessionDigest struct {
	AssistantMessages []string                `json:"assistant_messages,omitempty"`
	ToolCalls         []SessionDigestToolCall `json:"tool_calls,omitempty"`
	Truncated         bool                    `json:"truncated,omitempty"`
}

type SessionDigestToolCall struct {
	Tool string `json:"tool"`
	Args string `json:"args,omitempty"`
}

const (
	SessionLossReasonTurnTimeout      = "turn_timeout"
	SessionLossReasonLockConflict     = "lock_conflict"
	SessionLossReasonGatewayReconnect = "gateway_reconnect"
	SessionLossReasonProviderError    = "provider_error"
	SessionLossReasonProviderRefusal  = "provider_refusal"
	SessionLossReasonUnknown          = "unknown"
)

// RegisterPayload is sent by a claw on connect.
type RegisterPayload struct {
	ClawID         string   `json:"claw_id"`
	Name           string   `json:"name"`
	Template       string   `json:"template"`
	Token          string   `json:"token"`                      // hub claw token for auth
	ModelAuthToken string   `json:"model_auth_token,omitempty"` // per-claw proof for managed model credentials
	GatewayReady   *bool    `json:"gateway_ready,omitempty"`    // true once openclaw gateway session is established; nil means unknown (old bridge, assume ready)
	Channel        string   `json:"channel,omitempty"`          // "status" for status channel, empty for main
	BridgeVersion  string   `json:"bridge_version,omitempty"`   // protocol negotiation; absent on old bridges
	Protocols      []string `json:"protocols,omitempty"`        // conversation.v1 and, on new bridges, control.v2
	Capabilities   []string `json:"capabilities,omitempty"`     // optional narrow bridge capabilities
}

// CheckpointCreatePayload asks a connected bridge to prepare a checkpoint.
type CheckpointCreatePayload struct {
	CheckpointID string `json:"checkpoint_id"`
	Reason       string `json:"reason"`
	HubURL       string `json:"hub_url"`
	ClawToken    string `json:"claw_token"`
}

// MaxCheckpointBlobBytes is the largest single file the hub accepts in a checkpoint.
const MaxCheckpointBlobBytes = 256 << 20

// IsOpenClawAgentDBFile reports whether the file at path belongs to OpenClaw's
// runtime agent database: any openclaw-agent.sqlite* file (the database, its
// -wal and -shm sidecars, companion lock databases, temp copies) inside the
// OpenClaw agents directory. These must never be checkpointed or restored. The
// gateway already has a fresh database open when a restore runs, and writing
// another sandbox's WAL and shared-memory index under it corrupts its view of
// the schema ("no such table: session_nodes"), so the bridge can never open a
// session. Files outside .openclaw/agents/, such as a user's backup copy in
// the workspace, are still captured.
func IsOpenClawAgentDBFile(filePath string) bool {
	slashed := "/" + filepath.ToSlash(filePath)
	return strings.Contains(slashed, "/.openclaw/agents/") &&
		strings.HasPrefix(path.Base(slashed), "openclaw-agent.sqlite")
}

// CheckpointFile describes one content-addressed file in a bridge checkpoint.
type CheckpointFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Mode   int64  `json:"mode"`
}

// CheckpointPlan is sent by the bridge before uploading checkpoint blobs.
type CheckpointPlan struct {
	CheckpointID string           `json:"checkpoint_id"`
	RootSHA256   string           `json:"root_sha256"`
	Files        []CheckpointFile `json:"files"`
}

// CheckpointPlanAck tells the bridge which content blobs the hub does not have yet.
type CheckpointPlanAck struct {
	Upload []string `json:"upload"`
}

// CheckpointComplete is sent after all missing blobs have been uploaded.
type CheckpointComplete struct {
	CheckpointID string `json:"checkpoint_id"`
	RootSHA256   string `json:"root_sha256"`
	Error        string `json:"error,omitempty"`
}

type VolumeAttachPayload struct {
	RequestID  string `json:"request_id"`
	LeaseID    string `json:"lease_id"`
	ClawID     string `json:"claw_id"`
	LeaseToken string `json:"lease_token"`
	Name       string `json:"name"`
	Mode       string `json:"mode"`
	Mount      string `json:"mount"`
	HubURL     string `json:"hub_url"`
	ClawToken  string `json:"claw_token"`
}

type VolumeAttachAck struct {
	RequestID string `json:"request_id"`
	LeaseID   string `json:"lease_id"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
}

// SessionModelPayload asks the bridge to switch the OpenClaw session model.
// Model nil = reset to agents.defaults.model (sessions.patch {model:null}).
type SessionModelPayload struct {
	RequestID  string  `json:"request_id"`
	Model      *string `json:"model"`
	Generation int64   `json:"generation"`         // claws.desired_model_generation; bridge ignores lower values
	StageID    string  `json:"stage_id,omitempty"` // logging only
}

// SessionModelAck answers a session_model (Source "request"), or reports a
// bridge-side re-apply (Source "reapply") or a first-turn fallback (Source "turn").
type SessionModelAck struct {
	RequestID  string `json:"request_id,omitempty"` // empty unless Source == "request"
	Source     string `json:"source"`               // "request" | "reapply" | "turn"
	Generation int64  `json:"generation"`           // the request's generation; for "stale": the bridge's persisted generation
	OK         bool   `json:"ok"`
	Status     string `json:"status,omitempty"`      // "applied" | "pending" | "stale" | "fell_back" | "reapplied"
	Transient  bool   `json:"transient,omitempty"`   // !OK: gateway unreachable; intent kept
	FellBack   bool   `json:"fell_back,omitempty"`   // bridge already patched model:null
	ErrorClass string `json:"error_class,omitempty"` // "patch_rejected" or a ClassifySessionModelError class
	Model      string `json:"model,omitempty"`       // request: model the gateway resolved (display only); reapply/turn: the stage model that failed
	Error      string `json:"error,omitempty"`       // gateway text, truncated by the bridge to 300 runes
}

// SessionModelAck.Source values.
const (
	SessionModelSourceRequest = "request"
	SessionModelSourceReapply = "reapply"
	SessionModelSourceTurn    = "turn"
)

// SessionModelAck.Status values.
const (
	SessionModelStatusApplied   = "applied"
	SessionModelStatusPending   = "pending"
	SessionModelStatusStale     = "stale"
	SessionModelStatusFellBack  = "fell_back"
	SessionModelStatusReapplied = "reapplied"
)

type VolumeSyncPayload struct {
	RequestID  string `json:"request_id"`
	LeaseID    string `json:"lease_id"`
	ClawID     string `json:"claw_id"`
	LeaseToken string `json:"lease_token"`
	Name       string `json:"name"`
	Mode       string `json:"mode"`
	Mount      string `json:"mount"`
	HubURL     string `json:"hub_url"`
	ClawToken  string `json:"claw_token"`
}

type VolumeSyncAck struct {
	RequestID string `json:"request_id"`
	LeaseID   string `json:"lease_id"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
}
