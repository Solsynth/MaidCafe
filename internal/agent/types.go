// Package agent implements the daemon's provider-neutral coding-agent module.
//
// Every coding agent is adapted to one session contract: a session has a
// working directory, a normalized event stream, an input surface (prompt,
// steer, follow-up), live configuration and an optional command catalog.
// Drivers differ in how they talk to the agent — a long-lived JSON-RPC
// process for omp/pi, a one-shot streaming JSONL turn for claude/codex/
// opencode, or a tmux pane for interactive TUIs — but the HTTP API and the
// event model stay the same.
package agent

import (
	"errors"
	"fmt"
	"net/http"
)

// ModuleVersion is reported by GET /api/v1/agent/health.
const ModuleVersion = 1

// Backend names a transport driver. Clients never need to care which one a
// session uses; the value is exposed for diagnostics and capability display.
type Backend string

const (
	BackendRPC        Backend = "rpc"
	BackendStructured Backend = "structured"
	BackendACP        Backend = "acp"
	BackendPTY        Backend = "pty"
	BackendTmux       Backend = "tmux"
	BackendHook       Backend = "hook"
)

// Session statuses mirrored from the MaidKit model.
const (
	StatusRunning = "running"
	StatusIdle    = "idle"
	StatusWaiting = "waiting"
	StatusExited  = "exited"
	StatusUnknown = "unknown"
)

// Event kinds mirrored from the MaidKit model.
const (
	EventMessage  = "message"
	EventThinking = "thinking"
	EventTool     = "tool"
	EventTodo     = "todo"
	EventMetrics  = "metrics"
	EventTerminal = "terminal"
	EventImage    = "image"
	EventStatus   = "status"
	EventError    = "error"
)

// Tool statuses.
const (
	ToolRunning   = "running"
	ToolCompleted = "completed"
	ToolFailed    = "failed"
)

// Input modes accepted by POST /sessions/:id/input.
const (
	InputPrompt   = "prompt"
	InputSteer    = "steer"
	InputFollowUp = "followUp"
)

// AgentSpec describes one coding-agent CLI the module knows how to recognise
// and drive.
type AgentSpec struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	Binaries         []string  `json:"binaries"`
	Backends         []Backend `json:"backends"`
	SupportsImages   bool      `json:"supports_images"`
	DefaultBackend   Backend   `json:"default_backend"`
	Persistent       bool      `json:"persistent"`
	SupportsSteering bool      `json:"supports_steering"`
	SupportsCommands bool      `json:"supports_commands"`
	SupportsConfig   bool      `json:"supports_config"`
}

// Catalog is the ordered list of supported coding agents.
var Catalog = []AgentSpec{
	{
		ID: "codex", Name: "Codex", Binaries: []string{"codex"},
		Backends: []Backend{BackendStructured, BackendPTY, BackendTmux}, DefaultBackend: BackendStructured,
	},
	{
		ID: "claude", Name: "Claude Code", Binaries: []string{"claude", "claude-code"},
		Backends: []Backend{BackendStructured, BackendPTY, BackendTmux}, DefaultBackend: BackendStructured,
	},
	{
		ID: "antigravity", Name: "Antigravity", Binaries: []string{"agy", "antigravity", "antigravity-cli"},
		Backends: []Backend{BackendACP, BackendPTY, BackendTmux}, DefaultBackend: BackendACP,
		SupportsCommands: true, SupportsConfig: true, SupportsImages: true,
	},
	{
		ID: "opencode", Name: "OpenCode", Binaries: []string{"opencode"},
		Backends: []Backend{BackendStructured, BackendACP, BackendPTY, BackendTmux}, DefaultBackend: BackendStructured,
		SupportsCommands: true, SupportsConfig: true, SupportsImages: true,
	},
	{
		ID: "pi", Name: "Pi", Binaries: []string{"pi", "pi-coding-agent"},
		Backends: []Backend{BackendRPC, BackendStructured, BackendPTY, BackendTmux}, DefaultBackend: BackendRPC,
		Persistent: true, SupportsSteering: true, SupportsCommands: true, SupportsConfig: true,
	},
	{
		ID: "omp", Name: "Oh My Pi", Binaries: []string{"omp", "oh-my-pi"},
		Backends: []Backend{BackendRPC, BackendStructured, BackendPTY, BackendTmux}, DefaultBackend: BackendRPC,
		SupportsImages: true, Persistent: true, SupportsSteering: true,
		SupportsCommands: true, SupportsConfig: true,
	},
}

// Spec returns the catalog definition for id.
func Spec(id string) (AgentSpec, bool) {
	for _, spec := range Catalog {
		if spec.ID == id {
			return spec, true
		}
	}
	return AgentSpec{}, false
}

// AgentHealth is one entry in the health catalog.
type AgentHealth struct {
	AgentSpec
	Available bool   `json:"available"`
	Binary    string `json:"binary,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Health is the GET /api/v1/agent/health response.
type Health struct {
	OK       bool          `json:"ok"`
	Version  int           `json:"version"`
	Tmux     bool          `json:"tmux"`
	Backends []string      `json:"backends"`
	Agents   []AgentHealth `json:"agents"`
}

// Image is an inline image carried by an event. It accepts the same JSON
// shape MaidKit uses for daemon images.
type Image struct {
	MimeType   string `json:"mime_type,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
	Name       string `json:"name,omitempty"`
}

// TodoItem is one structured task in a session's HUD todo list.
type TodoItem struct {
	Content string `json:"content"`
	Status  string `json:"status"`
	Phase   string `json:"phase,omitempty"`
}

// HUDState is the session's at-a-glance status strip: context budget, live
// todo list, queued message count and token rate. Fields are omitted until an
// agent reports them.
type HUDState struct {
	ContextUsed     *int       `json:"context_used,omitempty"`
	ContextWindow   *int       `json:"context_window,omitempty"`
	ContextRatio    *float64   `json:"context_ratio,omitempty"`
	Todos           []TodoItem `json:"todos,omitempty"`
	QueuedMessages  *int       `json:"queued_messages,omitempty"`
	TokensPerSecond *float64   `json:"tokens_per_second,omitempty"`
}

// Event is one normalized timeline entry. The same id may be emitted more
// than once: a later emission replaces the earlier snapshot (tool cards move
// from running to completed, streamed text is updated in place).
type Event struct {
	ID           string   `json:"id"`
	Cursor       uint64   `json:"cursor,omitempty"`
	Kind         string   `json:"kind"`
	Role         string   `json:"role,omitempty"`
	Text         string   `json:"text,omitempty"`
	Title        string   `json:"title,omitempty"`
	Images       []Image  `json:"images,omitempty"`
	Timestamp    string   `json:"timestamp,omitempty"`
	Streaming    bool     `json:"streaming,omitempty"`
	ToolCallID   string   `json:"tool_call_id,omitempty"`
	ToolName     string   `json:"tool_name,omitempty"`
	ToolInput    string   `json:"tool_input,omitempty"`
	ToolOutput   string   `json:"tool_output,omitempty"`
	ToolStatus   string   `json:"tool_status,omitempty"`
	DurationMs   *int64   `json:"duration_ms,omitempty"`
	InputTokens  *int     `json:"input_tokens,omitempty"`
	OutputTokens *int     `json:"output_tokens,omitempty"`
	CachedTokens *int     `json:"cached_tokens,omitempty"`
	CostUSD      *float64 `json:"cost_usd,omitempty"`
	Model        string   `json:"model,omitempty"`
}

// SlashCommand is one entry in an agent's live slash-command catalog.
type SlashCommand struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
	Source      string   `json:"source,omitempty"`
}

// SessionView is a session snapshot returned by the HTTP API.
type SessionView struct {
	ID                string         `json:"id"`
	Agent             string         `json:"agent"`
	Title             string         `json:"title"`
	Cwd               string         `json:"cwd,omitempty"`
	Status            string         `json:"status"`
	Backend           string         `json:"backend,omitempty"`
	Model             string         `json:"model,omitempty"`
	ReasoningEffort   string         `json:"reasoning_effort,omitempty"`
	PermissionMode    string         `json:"permission_mode,omitempty"`
	ProviderSessionID string         `json:"provider_session_id,omitempty"`
	TmuxSession       string         `json:"tmux_session,omitempty"`
	TmuxPane          string         `json:"tmux_pane,omitempty"`
	Command           string         `json:"command,omitempty"`
	PID               int            `json:"pid,omitempty"`
	Attached          bool           `json:"attached,omitempty"`
	Managed           bool           `json:"managed"`
	SupportsImages    bool           `json:"supports_images,omitempty"`
	Commands          []SlashCommand `json:"commands,omitempty"`
	HUD               *HUDState      `json:"hud,omitempty"`
	Cursor            uint64         `json:"cursor"`
	CreatedAt         string         `json:"created_at,omitempty"`
	UpdatedAt         string         `json:"updated_at,omitempty"`
	Error             string         `json:"last_error,omitempty"`
}

// EventPage is returned by GET /sessions/:id/events.
type EventPage struct {
	Cursor   uint64         `json:"cursor"`
	Events   []Event        `json:"events"`
	State    SessionView    `json:"state"`
	Commands []SlashCommand `json:"commands,omitempty"`
}

// StartRequest is the POST /api/v1/agent/sessions body.
type StartRequest struct {
	Agent                    string `json:"agent"`
	Cwd                      string `json:"cwd"`
	Title                    string `json:"title"`
	Backend                  string `json:"backend"`
	Model                    string `json:"model"`
	ReasoningEffort          string `json:"reasoning_effort"`
	PermissionMode           string `json:"permission_mode"`
	CreateDirectoryIfMissing bool   `json:"create_directory_if_missing"`
}

// InputRequest is the POST /sessions/:id/input body.
type InputRequest struct {
	Text   string `json:"text"`
	Submit *bool  `json:"submit"`
	Mode   string `json:"mode"`
}

// ConfigPatch is the PATCH /sessions/:id/config body. Nil / empty means leave
// the field unchanged; explicit null clears model or reasoning effort.
type ConfigPatch struct {
	Title           *string `json:"title"`
	Model           *string `json:"model"`
	ClearModel      bool    `json:"clear_model"`
	ReasoningEffort *string `json:"reasoning_effort"`
	ClearEffort     bool    `json:"clear_reasoning_effort"`
	PermissionMode  *string `json:"permission_mode"`
}

// HookRequest is the POST /api/v1/agent/hooks body. It creates a hook
// session when no matching session exists and appends an event to it.
type HookRequest struct {
	SessionID string `json:"session_id"`
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	Title     string `json:"title"`
	Cwd       string `json:"cwd"`
	Event     *Event `json:"event"`
	// Flat event fields are accepted for hook scripts that post one event
	// directly at the top level instead of nesting it under "event".
	Kind         string    `json:"kind"`
	Role         string    `json:"role"`
	Text         string    `json:"text"`
	EventTitle   string    `json:"event_title"`
	Images       []Image   `json:"images"`
	Streaming    bool      `json:"streaming"`
	ToolCallID   string    `json:"tool_call_id"`
	ToolName     string    `json:"tool_name"`
	ToolInput    string    `json:"tool_input"`
	ToolOutput   string    `json:"tool_output"`
	ToolStatus   string    `json:"tool_status"`
	DurationMs   *int64    `json:"duration_ms"`
	InputTokens  *int      `json:"input_tokens"`
	OutputTokens *int      `json:"output_tokens"`
	CachedTokens *int      `json:"cached_tokens"`
	CostUSD      *float64  `json:"cost_usd"`
	Model        string    `json:"model"`
	Status       string    `json:"status"`
	HUD          *HUDState `json:"hud,omitempty"`
}

// Error is a request-level failure with the HTTP status it maps to.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// NewError builds a status-bearing agent error.
func NewError(status int, format string, args ...any) *Error {
	return &Error{Status: status, Message: fmt.Sprintf(format, args...)}
}

// StatusOf extracts the HTTP status from an error, defaulting to 500.
func StatusOf(err error) int {
	var target *Error
	if errors.As(err, &target) && target.Status > 0 {
		return target.Status
	}
	return http.StatusInternalServerError
}

// MessageOf returns the client-facing error message.
func MessageOf(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
