package types

import (
	"encoding/json"
	"time"
)

// ── Message — provider-agnostic conversation format ──────────────────────

// MessageRole identifies who sent the message.
type MessageRole string

const (
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
)

// MessageMeta holds optional metadata about a message — invisible to providers.
type MessageMeta struct {
	IsCompaction      bool `json:"is_compaction,omitempty"`
	IsSystemGenerated bool `json:"is_system_generated,omitempty"`
	// Origin is the KIND of where a user prompt came from ("slack",
	// "colleague", "schedule", a caller's own word, …; older sessions keep the
	// string they were saved with, such as "slack:C1" or "scheduled", read as
	// written) — its data is OriginAttrs. The same value live events carry in
	// Event.Origin, persisted so a reloaded history can render it. Omitted
	// for the default ("user") and for every non-prompt message.
	Origin string `json:"origin,omitempty"`
	// Display is what a frontend shows for a user prompt INSTEAD of its text:
	// the full text goes to the model (and stays in the log), but a skill's whole
	// body or a long sub-agent report would flood a screen. It is the same value
	// the live prompt echo carries (Event.Output of received_prompt/follow_up_start,
	// from PromptWithDisplayText), persisted so a RELOADED history (/resume, a
	// fork, an import, session/messages) shows what the live echo showed instead
	// of the full text. Never sent to a provider. Omitted when the prompt is shown
	// as it is; an older message has none and is shown in full.
	Display string `json:"display,omitempty"`
	// OriginAttrs are the data of the prompt's origin that the origin string
	// itself does not carry (Slack: the sender, "user"; a task: "exit" or
	// "killed", "log"; a sub-agent: "result"; a schedule: "schedule", "from").
	// Filled by whoever delivers the prompt; read only by the request composer,
	// which writes them as attributes of the <origin> envelope the model sees.
	// Never sent as such and never shown. Omitted when none.
	OriginAttrs map[string]string `json:"origin_attrs,omitempty"`
}

// Shown is the text a frontend should display for a user prompt whose full
// text is text: the persisted Display when there is one, else text itself. It is
// nil-safe (a message without Meta, or an older one, shows in full) and is THE
// place frontends ask, so a live echo and a reloaded history cannot disagree.
func (m *MessageMeta) Shown(text string) string {
	if m != nil && m.Display != "" {
		return m.Display
	}
	return text
}

// Message is a single turn in a conversation.
// Stored in the session store in this neutral format — providers translate
// to their own wire format internally before making API calls.
type Message struct {
	Role  MessageRole   `json:"role"`
	Parts []ContentPart `json:"parts"`
	// CreatedAt is when the message was added to the session's log (UTC),
	// stamped by the store; zero (omitted) in messages written before it
	// existed. Display data for clients — never sent to a model.
	CreatedAt time.Time    `json:"created_at,omitzero"`
	Meta      *MessageMeta `json:"meta,omitempty"`
}

// ContentPart is one element within a message.
// Exactly one field is non-nil/non-empty per part.
type ContentPart struct {
	Text       string        `json:"text,omitempty"`        // plain text
	Image      *ImageData    `json:"image,omitempty"`       // base64 image (user only)
	Thinking   *ThinkingPart `json:"thinking,omitempty"`    // reasoning block (assistant only)
	ToolCall   *ToolCall     `json:"tool_call,omitempty"`   // tool invocation (assistant only)
	ToolResult *ToolResult   `json:"tool_result,omitempty"` // tool output (user only)
}

// ThinkingPart holds the model's reasoning content.
type ThinkingPart struct {
	Content   string `json:"content"`
	Signature string `json:"signature,omitempty"` // Anthropic cache signature
	// OpenAIItemID rides the provider-side reasoning item id for providers
	// whose backend verifies replayed reasoning by item id + opaque payload
	// (codex-oauth: encrypted_content is cryptographically bound to the
	// item's id — replaying it under a different id is rejected). Both
	// fields are provider-opaque round-trip tokens; only the issuing
	// provider should ever consume them.
	OpenAIItemID string `json:"openai_item_id,omitempty"`
}

// ── Constructors ──────────────────────────────────────────────────────────

func NewUserTextMessage(text string) Message {
	return Message{
		Role:  RoleUser,
		Parts: []ContentPart{{Text: text}},
	}
}

func NewUserImageMessage(text string, images []ImageData) Message {
	var parts []ContentPart
	for _, img := range images {
		img := img
		parts = append(parts, ContentPart{Image: &img})
	}
	if text != "" {
		parts = append(parts, ContentPart{Text: text})
	}
	return Message{Role: RoleUser, Parts: parts}
}

func NewAssistantTextMessage(text string) Message {
	return Message{
		Role:  RoleAssistant,
		Parts: []ContentPart{{Text: text}},
	}
}

func NewAssistantToolCallMessage(text string, thinking string, thinkingSig string, calls []ToolCall) Message {
	return NewAssistantToolCallMessageWithOpenAIReplay(text, thinking, "", thinkingSig, calls)
}

// NewAssistantToolCallMessageWithOpenAIReplay is NewAssistantToolCallMessage
// plus the codex-oauth reasoning-replay pair (item id + encrypted content) —
// both provider-opaque round-trip tokens the backend verifies together on the
// next turn. thinkingItemID empty means "no replay token" (claude-oauth, or a
// turn that produced no reasoning item).
func NewAssistantToolCallMessageWithOpenAIReplay(text string, thinking string, thinkingItemID string, thinkingSig string, calls []ToolCall) Message {
	var parts []ContentPart
	if thinking != "" {
		parts = append(parts, ContentPart{Thinking: &ThinkingPart{
			Content:      thinking,
			Signature:    thinkingSig,
			OpenAIItemID: thinkingItemID,
		}})
	}
	if text != "" {
		parts = append(parts, ContentPart{Text: text})
	}
	for _, tc := range calls {
		tc := tc
		parts = append(parts, ContentPart{ToolCall: &tc})
	}
	return Message{Role: RoleAssistant, Parts: parts}
}

func NewToolResultMessage(results []ToolResult) Message {
	var parts []ContentPart
	for _, r := range results {
		r := r
		parts = append(parts, ContentPart{ToolResult: &r})
	}
	return Message{Role: RoleUser, Parts: parts}
}

// ── Helpers ───────────────────────────────────────────────────────────────

// IsEmpty returns true if the message has no meaningful content.
func (m Message) IsEmpty() bool {
	return len(m.Parts) == 0
}

// HasContent reports whether an ASSISTANT message carries anything a model
// actually produced — text, reasoning or a tool call. An assistant reply with
// none (a stream that completed cleanly but empty — a known flake of some
// OpenAI-compatible gateways) must never be persisted or replayed.
func (m Message) HasContent() bool {
	for _, p := range m.Parts {
		if p.Text != "" || p.ToolCall != nil || p.Image != nil || p.ToolResult != nil ||
			(p.Thinking != nil && (p.Thinking.Content != "" || p.Thinking.Signature != "")) {
			return true
		}
	}
	return false
}

// UnmarshalJSON normalizes a stored "parts": null (written by older versions)
// to an empty slice, so a decoded message always has non-nil Parts.
func (m *Message) UnmarshalJSON(data []byte) error {
	type plain Message
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	if p.Parts == nil {
		p.Parts = []ContentPart{}
	}
	*m = Message(p)
	return nil
}

// TextContent returns all text parts concatenated.
func (m Message) TextContent() string {
	var s string
	for _, p := range m.Parts {
		s += p.Text
	}
	return s
}

// ToolCalls returns all tool call parts.
func (m Message) ToolCalls() []ToolCall {
	var calls []ToolCall
	for _, p := range m.Parts {
		if p.ToolCall != nil {
			calls = append(calls, *p.ToolCall)
		}
	}
	return calls
}

// MarshalJSON implements json.Marshaler — compact wire format. Parts is
// always an array — "parts": [] — never null, whatever produced the message:
// clients iterate it unconditionally.
func (m Message) MarshalJSON() ([]byte, error) {
	type wire struct {
		Role      MessageRole   `json:"role"`
		Parts     []ContentPart `json:"parts"`
		Meta      *MessageMeta  `json:"meta,omitempty"`
		CreatedAt time.Time     `json:"created_at,omitzero"`
	}
	parts := m.Parts
	if parts == nil {
		parts = []ContentPart{}
	}
	return json.Marshal(wire{Role: m.Role, Parts: parts, Meta: m.Meta, CreatedAt: m.CreatedAt})
}
