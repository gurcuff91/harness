package types

import (
	"encoding/json"
	"sort"
	"strings"
)

// Origin is where a prompt came from: a KIND — a plain word: "user", "acp",
// "herdr", "slack", "telegram", "colleague", "subagent", "task", "schedule", or a
// caller's own — and named attributes for everything else (Slack: the
// conversation, the thread, the sender; a task: its name, exit code and log).
// Never a concatenated string: code compares Kind and Attr, and the model reads
// the same thing as <origin type="<kind>" k="v"…> (agent/origin.go).
type Origin struct {
	Kind  string            `json:"kind"`
	Attrs map[string]string `json:"attrs,omitempty"`
}

// Origin attribute names used across harness.
const (
	// AttrConversation is the bound conversation a channel delivered a prompt
	// through (Slack: the channel id; Telegram: the bot id; a colleague: the
	// session's own colleague id). Routing matches on it.
	AttrConversation = "conversation"
	AttrThread       = "thread"
	AttrChat         = "chat"
	AttrUser         = "user"
	AttrFrom         = "from"
	AttrReply        = "reply"
	AttrName         = "name"
	AttrResult       = "result"
	AttrExit         = "exit"
	AttrKilled       = "killed"
	AttrLog          = "log"
	AttrSlug         = "slug"
	AttrSchedule     = "schedule"
)

// Attr returns the value of attribute k ("" when absent).
func (o Origin) Attr(k string) string { return o.Attrs[k] }

// Is reports whether o is of kind kind.
func (o Origin) Is(kind string) bool { return o.Kind == kind }

// KindOr is o's kind, or def when o has none.
func (o Origin) KindOr(def string) string {
	if o.Kind == "" {
		return def
	}
	return o.Kind
}

// IsZero reports an origin with no kind and no attributes.
func (o Origin) IsZero() bool { return o.Kind == "" && len(o.Attrs) == 0 }

// With returns a copy of o with attribute k set to v (an empty v sets nothing).
func (o Origin) With(k, v string) Origin {
	out := Origin{Kind: o.Kind, Attrs: make(map[string]string, len(o.Attrs)+1)}
	for kk, vv := range o.Attrs {
		out.Attrs[kk] = vv
	}
	if v != "" {
		out.Attrs[k] = v
	}
	if len(out.Attrs) == 0 {
		out.Attrs = nil
	}
	return out
}

// Copy returns a deep copy (an origin is stored and crosses goroutines).
func (o Origin) Copy() Origin { return o.With("", "") }

// Equal compares kind and attributes as sets.
func (o Origin) Equal(p Origin) bool {
	if o.Kind != p.Kind || len(o.Attrs) != len(p.Attrs) {
		return false
	}
	for k, v := range o.Attrs {
		if pv, ok := p.Attrs[k]; !ok || pv != v {
			return false
		}
	}
	return true
}

// SortedAttrKeys are o's attribute names in order: what makes every rendering
// of an origin deterministic.
func (o Origin) SortedAttrKeys() []string {
	keys := make([]string, 0, len(o.Attrs))
	for k := range o.Attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// String is a human-readable form for logs and screens, "slack conversation=C1
// thread=1.2". Display only: it is never parsed back.
func (o Origin) String() string {
	var b strings.Builder
	b.WriteString(o.Kind)
	for _, k := range o.SortedAttrKeys() {
		b.WriteByte(' ')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(o.Attrs[k])
	}
	return b.String()
}

// PromptOrigin is the whole origin a prompt echo (EventReceivedPrompt,
// EventFollowUpStart) carries: its kind and attributes.
func (e Event) PromptOrigin() Origin {
	return Origin{Kind: e.Origin, Attrs: e.OriginAttrs}.Copy()
}

// UnmarshalJSON reads an origin. The current form is the object {kind, attrs};
// a plain string is the OLD form — what a schedule saved by an older harness
// recorded ("slack:C0123"). It is read as it was written, the whole string as
// the kind, nothing parsed out of it: history stays history, and such a value
// matches no channel's conversation, so it is never mistaken for one.
func (o *Origin) UnmarshalJSON(b []byte) error {
	t := strings.TrimSpace(string(b))
	if t == "null" {
		*o = Origin{}
		return nil
	}
	if strings.HasPrefix(t, `"`) {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*o = Origin{Kind: s}
		return nil
	}
	type plain Origin
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*o = Origin(p)
	if len(o.Attrs) == 0 {
		o.Attrs = nil
	}
	return nil
}
