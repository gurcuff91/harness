package client

import (
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/types"
	"time"
)

// This file holds the typed response shapes the client decodes each endpoint
// into, turning this package into a real typed SDK over the API — callers get
// Go values, not map[string]any.
//
// Type-sourcing rule:
//   - Reuse a harness package's own wire type when it's LIGHTWEIGHT (stdlib- or
//     types-only deps) and is exactly what the endpoint serializes, so the
//     contract can't drift: types.* (zero deps), store.SessionMeta (deps types).
//   - Mirror the shape locally when reusing the owner would drag a HEAVY
//     dependency into this HTTP client for nothing: MCPStatus (mcp pulls in the
//     tools + config graph) and MemorySearchResult/Memory (memory pulls the
//     SQLite driver). The client should not import the MCP manager or the memory
//     store just to name a response.
//   - Define a local DTO when the response is a server-only shape with no shared
//     type at all: ServerInfo, Settings, Provider, Model, Session, Schedule,
//     Status, CommandDef/ParamDef.

// ServerInfo is GET /api/server — build/runtime facts about the server process.
type ServerInfo struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	CWD       string `json:"cwd"`
	PID       int    `json:"pid"`
	StartedAt string `json:"started_at"`
}

// Settings is GET/PATCH /api/settings — the persisted global defaults (the
// active model and thinking level new sessions inherit).
type Settings struct {
	ActiveModel   string `json:"active_model"`
	ThinkingLevel string `json:"thinking_level"`
}

// Provider is one element of GET /api/providers — a registered LLM provider and
// its live activation state.
type Provider struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	Active      bool   `json:"active"`
	Activation  string `json:"activation"`
	// IsSubscription is true for flat-fee subscription providers (e.g. Claude
	// Max) — used to branch connect (OAuth flow vs API-key prompt).
	IsSubscription bool `json:"is_subscription"`
	// CredentialType is the authoritative credential kind the provider needs:
	// "none" (auto-detected), "api_key", or "oauth".
	CredentialType string `json:"credential_type"`
	ModelCount     int    `json:"model_count"`
	// Error is why an ACTIVE provider has no models right now (its model fetch
	// failed) — what ModelCount 0 alone hides. Empty when there is nothing to
	// report.
	Error string `json:"error,omitempty"`
	// Dialect is the wire dialect of the provider's native API: "anthropic",
	// "openai" (Chat Completions), "openai-responses" or "ollama" — what its
	// proxy speaks.
	Dialect string `json:"dialect"`
	// ProxyPath is the provider's proxy root on the server
	// (/api/providers/{name}/proxy); Client.ProviderBaseURL joins it to the
	// server's address.
	ProxyPath string `json:"proxy_path"`
}

// Model is one element of GET /api/models — a model paired with its provider
// and full capability/pricing metadata (types.ModelMeta, embedded — this is
// where IsSubscription now lives; see types.ModelListing's doc comment).
type Model struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Dialect is the wire dialect of the provider's native API ("anthropic",
	// "openai", "openai-responses", "ollama") — what the provider proxy speaks
	// for this model.
	Dialect string `json:"dialect,omitempty"`
	types.ModelMeta
}

// Session is a session document from the session endpoints. It embeds the
// persisted store.SessionMeta and adds MaxIterations — the runtime field the
// server's sessionInfoDTO layers on top for GET/POST /api/sessions and
// resume (the list endpoint omits it, leaving it zero, which list consumers
// don't read).
type Session struct {
	store.SessionMeta
	MaxIterations int `json:"max_iterations,omitempty"`
	// ModelFallback is set on a resumed/forked session that was reopened on a
	// different model than it was saved with, because the saved model's
	// provider was unavailable. Model then names the model in use now. Nil in
	// the normal case.
	ModelFallback *ModelFallback `json:"model_fallback,omitempty"`
	// Channels are the external conversations a live session listens to.
	// Empty when none.
	Channels []ChannelInfo `json:"channels,omitempty"`
	// Subagents are the names of the sub-agents a live session has running,
	// in launch order. Empty when none.
	Subagents []string `json:"subagents,omitempty"`
	// Tasks are the background tasks (Bash commands run with background:true) a
	// live session has running, in launch order. Empty when none.
	Tasks []Task `json:"tasks,omitempty"`
	// MissingProfiles are bound profiles that are not registered right now:
	// skipped, their names kept. Empty when none.
	MissingProfiles []string `json:"missing_profiles,omitempty"`
}

// ModelFallback says a session was reopened on another model: From is what it
// was saved with and couldn't use, To what it runs on now (and is saved with
// from now on), Reason why From was unusable.
type ModelFallback struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

// Schedule is one element of GET /api/schedules — a cron-scheduled prompt in
// the read-only shape the server exposes (mirrors the ScheduleList tool).
type Schedule struct {
	Slug    string `json:"slug"`
	Cron    string `json:"cron"`
	Prompt  string `json:"prompt"`
	Runs    int    `json:"runs"`
	LastRun int64  `json:"last_run,omitempty"`
}

// Status is a 2xx action-confirmation body: {"status": {"code", "message"}}.
// Action endpoints (connect, disconnect, close, stop, prompt, exec command)
// return one so callers can confirm the outcome (e.g. code "started" vs
// "queued" for a prompt) rather than sniffing a raw body.
type Status struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// CommandDef and ParamDef mirror GET /api/sessions/{id}/commands — the dynamic
// command set a session accepts (built-ins plus its skills), which the palette
// and command dispatch drive off of.
type CommandDef struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Params      []ParamDef `json:"params"`
}

type ParamDef struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Required bool     `json:"required"`
	Values   []string `json:"values,omitempty"`
	// Unavailable is why each active provider missing from the model command's
	// Values has no models right now ("loading", "not responding", its error).
	Unavailable map[string]string `json:"unavailable,omitempty"`
}

// ContextBreakdown is GET /api/sessions/{id}/context — estimated token usage
// for the three context components (S/T/C). JSON tags match agent.ContextBreakdown.
type ContextBreakdown struct {
	System       int `json:"system"`       // S: full system prompt
	Tools        int `json:"tools"`        // T: all tool schemas (built-in + MCP)
	Conversation int `json:"conversation"` // C: working-set messages

	EstimatedTotal int `json:"estimated_total"`
	LastRealTotal  int `json:"last_real_total"`
	ContextWindow  int `json:"context_window"`
	FreeSpace      int `json:"free_space"`
}

// SessionInfo is GET /api/sessions/{id}/info — a consolidated, read-only
// snapshot of everything the TUI footer, Telegram /info, and any future
// frontend needs in a single round-trip. Only valid for active sessions.
type SessionInfo struct {
	// Version is the harness binary version (e.g. "v0.73.40").
	Version string `json:"version"`
	// Session is the full session metadata plus runtime max_iterations.
	Session Session `json:"session"`
	// Busy is true while the agent is actively processing a turn.
	Busy bool `json:"busy"`
	// QueueDepth is the number of prompts waiting behind the current turn.
	QueueDepth int `json:"queue_depth"`
	// Queue lists them, in the order they will run: full text, display text
	// (when it has one), origin, image count and arrival time. Always an array;
	// what to show, and how much of it, is the caller's decision.
	Queue []QueuedPrompt `json:"queue"`
	// MCPConnected is the number of MCP servers currently connected.
	MCPConnected int `json:"mcp_connected"`
	// ScheduleCount is the number of cron schedules owned by this session
	// (i.e. the schedules that will fire into it).
	ScheduleCount int `json:"schedule_count"`
	// OS and Arch are the system the session runs on (runtime.GOOS/GOARCH).
	OS   string `json:"os"`
	Arch string `json:"arch"`
	// Terminal is the terminal the session runs in ("Ghostty", a workspace
	// terminal with its address, …); empty for an agent with none (serve).
	Terminal string `json:"terminal,omitempty"`
}

// MCPServer is the settings-collection payload. It reuses types' own shape
// (stdlib-only) verbatim: the endpoints pass it straight through the
// SettingsManager, so this is the same struct end to end.
type MCPServer = types.MCPServer

// CustomProvider is the settings-collection payload for a user-configured
// LLM provider. Same reasoning as MCPServer: reuses types' own shape
// verbatim, since the endpoints pass it straight through SettingsManager.
type CustomProvider = types.CustomProvider

// MCPStatus is one element of GET /api/mcp/status — a configured MCP server's
// live connection state. Mirrors mcp.Status locally (rather than importing the
// mcp package, which pulls in the tools + config graph) since this HTTP client
// only ever decodes the value, never touches the manager.
type MCPStatus struct {
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
	ToolCount int    `json:"tool_count"`
	Error     string `json:"error,omitempty"`
}

// Memory is one stored memory entry (GET/PUT /api/memories/{slug}, and each
// item of a MemorySearchResult). CWD is the project path, or MemoryGlobalCWD
// for a global memory; CreatedAt/UpdatedAt are Unix milliseconds. Mirrors
// memory.Memory locally (the memory package pulls in the SQLite driver, which
// this client has no need for).
type Memory struct {
	Slug      string  `json:"slug"`
	CWD       string  `json:"cwd,omitempty"`
	Content   string  `json:"content,omitempty"`
	Score     float64 `json:"score,omitempty"`
	CreatedAt int64   `json:"created_at"`
	UpdatedAt int64   `json:"updated_at"`
}

// MemoryGlobalCWD is the cwd value that addresses GLOBAL (cross-project)
// memories in the memory API — mirrors memory.GlobalCWD. Pass it as the cwd of
// GetMemory/PutMemory/DeleteMemory, or as MemoryQuery.CWD for a global-only
// listing; a returned Memory with this CWD is a global one.
const MemoryGlobalCWD = "<global>"

// MemoryQuery are the typed filters of SearchMemories (GET /api/memories).
// The zero value lists everything, newest first, 10 per page, with content.
type MemoryQuery struct {
	CWD            string // "" = all projects; MemoryGlobalCWD = globals only; a path = that project + globals
	Query          string // full-text search (ranked by Score); "" = list mode, most recently updated first
	WithoutContent bool   // omit Content (lightweight listing of slug/cwd/dates)
	Skip           int    // pagination offset
	Limit          int    // page size (server default 10)
}

// MemorySearchResult is GET /api/memories — a paginated memory query response.
// Mirrors memory.SearchResult (see Memory for why it's mirrored, not imported).
type MemorySearchResult struct {
	Total    int      `json:"total"`
	Returned int      `json:"returned"`
	Skip     int      `json:"skip"`
	Limit    int      `json:"limit"`
	Results  []Memory `json:"results"`
}

// ChannelInfo is one conversation a session listens to: its channel type
// ("slack"), its id, and a readable name ("#producto-y", "@gus").
type ChannelInfo struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// QueuedPrompt is one prompt waiting behind the running turn (SessionInfo.Queue).
type QueuedPrompt = types.QueuedPrompt

// Task is a background task a live session has running (Session.Tasks).
type Task struct {
	Name      string    `json:"name"`
	PID       int       `json:"pid"`
	Log       string    `json:"log"`
	StartedAt time.Time `json:"started_at"`
}
