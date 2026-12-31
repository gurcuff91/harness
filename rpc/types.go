package rpc

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/gurcuff91/harness/types"
)

// ProtocolVersion is the protocol version this binary speaks. `initialize`
// must carry exactly this integer.
const ProtocolVersion = 1

// Empty is the params/result of an operation that takes or returns nothing
// (it serializes as `{}`).
type Empty struct{}

// ClientInfo identifies the client in `initialize`.
type ClientInfo struct {
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
}

// ToolDecl declares a tool whose implementation lives in the client: the
// binary calls it back with `tool/call` when the model uses it.
type ToolDecl struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// InputSchema is the tool's JSON Schema (object). Omitted = any object.
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// ProfileConfig is a profile: directives and declared tools that the sessions
// that enable it get.
type ProfileConfig struct {
	Directives []string   `json:"directives,omitempty"`
	Tools      []ToolDecl `json:"tools,omitempty"`
}

// ChannelConfig registers one input channel. Type is "slack", "telegram" or
// "colleagues". Options is specific to the type and optional: colleagues takes
// auto_join (bool: every session the agent opens joins as a colleague with a
// fresh name; default false — a session joins by asking for it, with
// SessionWithChannels/channels on session/new). An option the type does not
// have is an error, never ignored.
type ChannelConfig struct {
	Type    string         `json:"type"`
	Options map[string]any `json:"options,omitempty"`
}

// UnmarshalJSON refuses the old shape (a bare string) with a message that says
// what to send instead, and rejects unknown fields like every other params.
func (c *ChannelConfig) UnmarshalJSON(b []byte) error {
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '"' {
		return fmt.Errorf(`a channel is an object {"type": "slack"|"telegram"|"colleagues", "options": {…}}, not the string %s`, t)
	}
	type plain ChannelConfig
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var p plain
	if err := dec.Decode(&p); err != nil {
		return err
	}
	*c = ChannelConfig(p)
	return nil
}

// KindConfig picks one implementation of a pluggable piece by `kind`.
// Path is the location the kind needs (store: the base directory; memory: the
// database file) and is an error for a kind that has none.
type KindConfig struct {
	Kind string `json:"kind"`
	Path string `json:"path,omitempty"`
}

// ResourcesConfig turns on discovery of the project's context. Omit it and
// NOTHING is read from a session's directory (the default of agent.New too);
// "file" makes each session read its cwd's AGENTS.md, SYSTEM.md and skills;
// "client" has the client serve them (resources/load). Neither takes a path.
type ResourcesConfig struct {
	Kind string `json:"kind"`
}

// Config is the serializable agent configuration sent in `initialize`. Every
// field is optional.
type Config struct {
	ThinkingLevel   string                     `json:"thinking_level,omitempty"`
	SystemPrompt    string                     `json:"system_prompt,omitempty"`
	Directives      []string                   `json:"directives,omitempty"`
	MaxIterations   int                        `json:"max_iterations,omitempty"`
	MaxTokens       int                        `json:"max_tokens,omitempty"`
	DisallowedTools []string                   `json:"disallowed_tools,omitempty"`
	MCPServers      map[string]types.MCPServer `json:"mcp_servers,omitempty"`
	Profiles        map[string]ProfileConfig   `json:"profiles,omitempty"`
	Tools           []ToolDecl                 `json:"tools,omitempty"`
	EnableScheduler bool                       `json:"enable_scheduler,omitempty"`
	EnableWebSearch bool                       `json:"enable_web_search,omitempty"`
	EnableAsk       bool                       `json:"enable_ask,omitempty"`
	Terminal        string                     `json:"terminal,omitempty"`
	// Channels are the input channels to register: {"type": "slack" |
	// "telegram" | "colleagues", "options": {…}}. One whose credentials are
	// missing is an error; so is an option its type does not have.
	Channels []ChannelConfig `json:"channels,omitempty"`
	// Store: kind "file" (path = base directory, default
	// ~/.harness/agent/sessions) or "ephemeral" (in memory).
	Store *KindConfig `json:"store,omitempty"`
	// Memory: kind "sqlite" (path = database file, default
	// ~/.harness/agent/memory.db) or "client" (the client serves memory/*
	// requests; no path). Omitted = no memory.
	Memory *KindConfig `json:"memory,omitempty"`
	// Settings: kind "file" (default; path = settings file, omitted = the
	// process's ~/.harness/settings.json), "ephemeral" (in memory) or "client"
	// (the client serves settings/* requests).
	Settings *KindConfig `json:"settings,omitempty"`
	// Credentials: the same kinds for secrets (default
	// ~/.harness/credentials.json, 0600).
	Credentials *KindConfig `json:"credentials,omitempty"`
	// Resources: omit it and nothing is discovered (agent.New's default); kind
	// "file" makes each session read its cwd's AGENTS.md, SYSTEM.md and skills,
	// "client" asks the client for them (resources/load).
	Resources *ResourcesConfig `json:"resources,omitempty"`
}

// InitializeParams are the params of `initialize`.
type InitializeParams struct {
	ProtocolVersion int        `json:"protocol_version"`
	ClientInfo      ClientInfo `json:"client_info"`
	Config          Config     `json:"config"`
}

// Capabilities says what this binary does for the connection.
type Capabilities struct {
	// Channels are the input channels registered for this agent.
	Channels []string `json:"channels"`
}

// InitializeResult is the result of `initialize`.
type InitializeResult struct {
	ProtocolVersion int          `json:"protocol_version"`
	HarnessVersion  string       `json:"harness_version"`
	Capabilities    Capabilities `json:"capabilities"`
}

// ToolCallParams are the params of the `tool/call` request the binary sends.
type ToolCallParams struct {
	SessionID  string          `json:"session_id"`
	ToolCallID string          `json:"tool_call_id"`
	Name       string          `json:"name"`
	Input      json.RawMessage `json:"input"`
}

// ToolCallResult is what the client answers to `tool/call`.
type ToolCallResult struct {
	Content string            `json:"content"`
	Images  []types.ImageData `json:"images,omitempty"`
	IsError bool              `json:"is_error,omitempty"`
}

// ToolCancelParams are the params of the `tool/cancel` notification the binary
// sends when a pending `tool/call` is abandoned (session stop, shutdown).
type ToolCancelParams struct {
	ToolCallID string `json:"tool_call_id"`
}
