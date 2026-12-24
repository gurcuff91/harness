// Package tools — the SessionInfo built-in tool: a small, purely
// informational snapshot of the session's own identity/config
// (id, cwd, name, model, thinking, created_at), environment (harness
// version, connected MCPs, owned schedules), and accumulated usage
// (tokens/cache/cost/context). Always registered like any other built-in
// (see agent.go's buildSessionTools) — no dedicated AgentOptions.EnableX
// flag; DisallowedTools is the only way to turn it off.
//
// This package used to also hold SessionSearch (full-text search over the
// session's own history) — removed for being largely unused in practice
// and redundant with persistent memory (MemoWrite/MemoSearch); see
// docs/plans/2026-09-22-sessionsearch-removal.md.
package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/gurcuff91/harness/types"
)

// SessionInfoSnapshot is the JSON shape SessionInfo returns. Deliberately
// excludes CompactCount and LastActiveAt (neither carries actionable value
// for the model — CompactCount is an internal bookkeeping counter, and
// LastActiveAt is redundant for a session that is, by definition, active
// right now) and MaxIterations (implementation detail of the ReAct loop's
// iteration budget, not something the model should reason about). Mirrors
// the same fields the TUI's `/info` panel shows, minus those two.
type SessionInfoSnapshot struct {
	ID        string `json:"id"`
	CWD       string `json:"cwd"`
	Name      string `json:"name"`
	Model     string `json:"model"`
	Thinking  string `json:"thinking"`
	CreatedAt string `json:"created_at"`

	// Environment — harness version, counts of other active integrations, the
	// system, the terminal (only when the session runs in one), and the
	// external conversations it listens to. No hostname, no user name: a turn
	// started from Slack can call this tool.
	Version       string               `json:"version"`
	MCPConnected  int                  `json:"mcp_connected"`
	ScheduleCount int                  `json:"schedule_count"`
	OS            string               `json:"os"`
	Arch          string               `json:"arch"`
	Terminal      string               `json:"terminal,omitempty"`
	Channels      []SessionChannelInfo `json:"channels"`
	// Tasks are the background tasks (Bash with background:true) still running:
	// what to kill, and where each one's output is. Always an array.
	Tasks []SessionTaskInfo `json:"tasks"`

	// Usage — accumulated over the session's lifetime. Exposing this to the
	// model is a deliberate reversal of an earlier, stricter convention
	// ("never surface spend to the model") — Gus's explicit call: this is
	// valuable self-awareness for the model (e.g. "am I burning a lot of
	// context/budget on this turn"), same data the TUI footer already shows
	// the human.
	InputTokens   int     `json:"input_tokens"`
	OutputTokens  int     `json:"output_tokens"`
	CacheRead     int     `json:"cache_read"`
	CacheWrite    int     `json:"cache_write"`
	CostUSD       float64 `json:"cost_usd"`
	ContextUsage  float64 `json:"context_usage"`
	ContextWindow int     `json:"context_window"`
}

// SessionTaskInfo is one background task in the SessionInfo snapshot.
type SessionTaskInfo struct {
	Name string `json:"name"`
	PID  int    `json:"pid"`
	Log  string `json:"log"`
}

// SessionChannelInfo is one conversation the session listens to.
type SessionChannelInfo struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SessionInfoProvider supplies the live snapshot SessionInfo returns — the
// agent injects a closure reading its own Session, keeping this package
// free of any dependency on agent/store's concrete types.
type SessionInfoProvider func() SessionInfoSnapshot

// SessionInfo returns the SessionInfo tool: a no-argument snapshot of the
// session's own identity/config.
func SessionInfo(provider SessionInfoProvider) Tool {
	return Tool{
		Def: types.ToolDef{
			Name:        ToolSessionInfo,
			Description: "This session's own snapshot: id, name, working directory, model, thinking level, harness version, OS and architecture, terminal, MCP servers, schedules, the background tasks still running (name, PID, log), the conversations it listens to, and token, cost and context usage.",
			InputSchema: json.RawMessage(`{
	"type": "object",
	"properties": {}
}`),
		},
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			snap := provider()
			if snap.Tasks == nil {
				snap.Tasks = []SessionTaskInfo{} // [] means "none running"; null would read as "unknown"
			}
			out, err := json.MarshalIndent(snap, "", "  ")
			if err != nil {
				return "", fmt.Errorf("marshal session info: %w", err)
			}
			return string(out), nil
		},
	}
}
