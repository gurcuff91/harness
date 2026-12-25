package types

import "time"

// ── Agent event types ────────────────────────────────────────────────────

// EventType represents the type of agent event.
type EventType int

const (
	// ── Turn lifecycle ────────────────────────────────────────────────────
	EventTurnStart EventType = iota // user turn started
	EventTurnEnd                    // user turn finished (final response ready)

	// ── ReAct loop ─────────────────────────────────────────────────────────
	EventLoopStart // one ReAct iteration started
	EventLoopEnd   // one ReAct iteration finished

	// ── Streaming — text ───────────────────────────────────────────────────
	EventStreamTextDelta // streamed text fragment from LLM
	EventStreamTextEnd   // text stream finished (footer should render)

	// ── Streaming — thinking ───────────────────────────────────────────────
	EventStreamThinkingDelta // streamed thinking/reasoning fragment
	EventStreamThinkingEnd   // thinking stream finished

	// ── Tools ──────────────────────────────────────────────────────────────
	EventToolStart     // LLM announced a tool call (name + ID known, args not yet)
	EventToolArgsDelta // tool arguments arriving in streaming fragments
	EventToolCall      // tool arguments complete, tool executed
	EventToolResult    // tool execution completed

	// ── Tokens & cost ──────────────────────────────────────────────────────
	EventTokens // token usage update (emitted on StreamUsage)

	// ── Errors ─────────────────────────────────────────────────────────────
	EventError // error occurred in the agent loop

	// ── Limits ─────────────────────────────────────────────────────────────
	EventMaxIterationsReached // agent reached max ReAct iterations limit (LLM summarized progress)
	EventFollowUpStart        // follow-up prompt about to process (Output = text, Origin = source)
	EventReceivedPrompt       // an immediate (non-queued) prompt was received (Output = text, Origin = source)

	// ── Compaction ─────────────────────────────────────────────────────────
	EventCompactStart // session compaction started
	EventCompactEnd   // session compaction finished
	EventStop         // turn was stopped by user

	// ── Resilience ─────────────────────────────────────────────────────────
	EventRetry // a transient network failure is being retried (Attempt/MaxAttempts/Message)

	// ── Sub-agents ─────────────────────────────────────────────────────────
	EventSubagentStart // a sub-agent was launched by the Subagent tool (Subagent = its name)
	EventSubagentStop  // a sub-agent ended (Subagent = its name, SubagentResult = how); always emitted

	// ── Background tasks ───────────────────────────────────────────────────
	EventTaskStart // a Bash command was launched in the background (Task = its name, TaskPID, TaskLog)
	EventTaskStop  // a background task ended (Task = its name, TaskResult = how, TaskExit = its code); always emitted
)

// Background task results (Event.TaskResult of an EventTaskStop).
const (
	TaskExited    = "exited"    // it ended by itself; TaskExit is its exit code (0 = success)
	TaskKilled    = "killed"    // a signal ended it (a `kill`, the system); TaskExit is meaningless
	TaskCancelled = "cancelled" // its session (or its agent, or the TUI) closed and it was stopped
)

// Sub-agent results (Event.SubagentResult of an EventSubagentStop).
const (
	SubagentOK        = "ok"        // it finished and its answer is delivered to the parent
	SubagentError     = "error"     // it failed or ran out of iterations; the parent is told
	SubagentCancelled = "cancelled" // its parent session closed under it; nothing is delivered
)

// TokenUsage carries token counts and derived metrics for an EventTokens event.
//
// Every field has exactly ONE semantic, stated below, and at least one real
// consumer. Two semantics coexist here on purpose, for two genuinely
// different questions:
//
//   - LIVE CONTEXT ("how full is the model's window right now?") — Input,
//     ContextUsage, ContextWindow. These shrink after a compaction and are
//     the basis for the auto-compact trigger.
//   - SESSION HISTORY ("what has this session consumed in total?") —
//     TotalInput, TotalOutput, CacheRead, CacheWrite, CostUSD. These only
//     ever grow, mirror SessionStats on disk 1:1, and are what a footer or
//     billing view should show.
//
// The history fields deliberately carry the SAME values SessionStats
// persists, so a client that loads stats on resume and then consumes this
// event never sees a value change meaning underneath it (a real bug before:
// the footer showed the session total on resume, then dropped to the current
// turn's numbers on the first event).
type TokenUsage struct {
	// ── Live context (per-turn; shrinks on compaction) ──────────────────
	// Input is the total context sent to the model on the last request:
	// fresh + cache-read + cache-write tokens. ContextUsage is that same
	// number over ContextWindow — one truth, two presentations, because ACP's
	// usage_update takes raw tokens (used/size) while the TUI footer takes
	// the ratio.
	Input         int     // tokens sent last request (= current context size)
	ContextUsage  float64 // Input / ContextWindow (0.0–1.0)
	ContextWindow int     // model context window size (tokens)

	// ── Session history (accumulated; mirrors SessionStats on disk) ─────
	// CacheRead/CacheWrite are accumulated (not per-turn) so they match
	// TotalInput/TotalOutput's semantic — they're named without the Total
	// prefix only because that's the wire name clients already consume.
	TotalInput  int     // = SessionStats.InputTokens
	TotalOutput int     // = SessionStats.OutputTokens
	CacheRead   int     // = SessionStats.CacheRead (accumulated)
	CacheWrite  int     // = SessionStats.CacheWrite (accumulated)
	CostUSD     float64 // = SessionStats.CostUSD (accumulated)
}

// Event carries information about what's happening in the agent loop.
type Event struct {
	Type          EventType
	Loop          int
	MaxIterations int    // configured max ReAct iterations (populated on EventMaxIterationsReached)
	ToolID        string // unique tool call ID (from LLM) — correlates Start/ArgsDelta/Call/Result
	ToolName      string
	ToolArgs      string
	Output        string         // generic output (tool results, turn text)
	Message       string         // error messages (EventError)
	Details       map[string]any // structured error details, if any (EventError)
	// Subagent is the generated name of the sub-agent an EventSubagentStart/Stop
	// is about ("scorpion-hero"); SubagentResult is how it ended (SubagentOK,
	// SubagentError or SubagentCancelled) and is set on the Stop only.
	Subagent       string
	SubagentResult string
	// Task is the generated name of the background task an EventTaskStart/Stop
	// is about; TaskPID and TaskLog (the temp file with its output) are set on
	// both; TaskResult (TaskExited, TaskKilled, TaskCancelled) and TaskExit (its
	// exit code, meaningful only for TaskExited) on the Stop only.
	Task       string
	TaskPID    int
	TaskLog    string
	TaskResult string
	TaskExit   int
	Summary    string // compaction summary (EventCompactEnd)
	Origin     string // prompt source for EventReceivedPrompt/EventFollowUpStart: its KIND ("user", "slack", "colleague", …)
	// OriginAttrs are the rest of a prompt's origin (Slack: conversation, thread,
	// user; a task: name, exit, log; …) — the origin is Origin + OriginAttrs.
	OriginAttrs map[string]string
	// MessageIndex is the absolute index of the user message a
	// EventReceivedPrompt/EventFollowUpStart echoes — already stored when the
	// event fires, so clients can fetch it (or its images) immediately.
	MessageIndex int
	// Attempt / MaxAttempts describe an EventRetry: attempt Attempt (2-based —
	// the one about to run) of MaxAttempts; Message is the error retried.
	Attempt     int
	MaxAttempts int
	// Images describes the prompt's attached images for
	// EventReceivedPrompt/EventFollowUpStart — metadata only, never the
	// bytes (fetch them by MessageIndex + position).
	Images   []ImageRef
	Delta    string
	Tokens   TokenUsage
	Duration time.Duration
	IsError  bool
}

// ImageRef describes one image of a prompt, without its payload: the n-th
// image (0-based, in message order) of the message at Event.MessageIndex,
// served by GET /api/sessions/{id}/messages/{index}/images/{n}.
type ImageRef struct {
	MimeType string `json:"mime_type"`
	Bytes    int    `json:"bytes"` // decoded size
}

// Handler receives events from the agent loop for rendering.
type Handler func(Event)

// ── Prompt status ────────────────────────────────────────────────────────

// PromptStatus indicates whether a prompt started immediately or was queued.
type PromptStatus int

const (
	PromptStarted PromptStatus = iota // prompt was dequeued and is now processing
	PromptQueued                      // prompt was added to the queue (session was busy)
)
