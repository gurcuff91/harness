package types

import "time"

// QueuedPrompt is one prompt waiting behind the running turn (agent.Session.QueuedPrompts,
// Session.QueuedPrompts). The API hands over the data; what to show, and how
// much of it, is each frontend's decision.
type QueuedPrompt struct {
	// Text is exactly what the model will receive, in full.
	Text string `json:"text"`
	// DisplayText is what a frontend should show instead of Text
	// (PromptWithDisplayText: "Skill:name", "subagent:kano reply (12 lines)");
	// empty when Text itself is what to show.
	DisplayText string `json:"display_text,omitempty"`
	// Origin is the kind of where the prompt came from ("user", "slack",
	// "colleague", "subagent", …); "user" when none was set. OriginAttrs are the
	// rest of the origin (Slack: conversation, thread, user; …), omitted when none.
	Origin      string            `json:"origin"`
	OriginAttrs map[string]string `json:"origin_attrs,omitempty"`
	// Images is how many images the prompt carries (their bytes are not listed).
	Images int `json:"images"`
	// QueuedAt is when the prompt arrived, in UTC.
	QueuedAt time.Time `json:"queued_at"`
}
