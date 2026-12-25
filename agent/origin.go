package agent

import (
	"html"
	"sort"
	"strings"

	"github.com/gurcuff91/harness/internal/envelope"
	"github.com/gurcuff91/harness/types"
)

// Every prompt reaches the model inside one envelope that names where it came
// from: <origin type="<origin>" attr="…">body</origin>. Design:
// docs/plans/2026-12-24-prompt-origin-envelope-design.md.
//
// It is COMPOSED when a request is built (withOrigins), never stored and never
// shown: the store keeps the clean text plus Meta.Origin and Meta.OriginAttrs,
// and every screen (echo, display text, queue, /resume, GET /messages, exports)
// shows that clean text. The model is the only reader of the envelope.

// originEscape neutralizes <origin and </origin in a body: no prompt can close
// its envelope or open a fake one (a Slack message must not be able to write
// <origin type="user">).
var originEscape = envelope.For("origin")

// maxOriginValueLen caps an attribute value: type can be a caller's free string.
const maxOriginValueLen = 200

// withOrigins returns msgs with every PROMPT wrapped in its <origin> envelope.
// It works on copies and never touches the stored messages. A prompt is a user
// message that carries text and is not a tool result nor a compaction summary;
// everything else passes untouched. No origin stored means the person
// ("user"), the default prompts have always had. The rule is the same for old
// and new messages: one stored with an old envelope (<slack …>) is wrapped too,
// nested — nothing is read from the text.
func withOrigins(msgs []types.Message) []types.Message {
	out := make([]types.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m
		if !isPrompt(m) {
			continue
		}
		origin := OriginUser
		var attrs map[string]string
		if m.Meta != nil {
			if m.Meta.Origin != "" {
				origin = m.Meta.Origin
			}
			attrs = m.Meta.OriginAttrs
		}
		parts := make([]types.ContentPart, len(m.Parts))
		copy(parts, m.Parts)
		for j := range parts {
			if parts[j].Text != "" {
				parts[j].Text = originEnvelope(origin, attrs, parts[j].Text)
				break // the prompt's text is its first text part
			}
		}
		out[i].Parts = parts
	}
	return out
}

// isPrompt reports whether m is a prompt the model should see wrapped.
func isPrompt(m types.Message) bool {
	if m.Role != types.RoleUser {
		return false
	}
	if m.Meta != nil && m.Meta.IsCompaction {
		return false
	}
	hasText := false
	for _, p := range m.Parts {
		if p.ToolResult != nil {
			return false
		}
		if p.Text != "" {
			hasText = true
		}
	}
	return hasText
}

// originEnvelope writes one envelope. Attributes come in key order, so the same
// message always gives the same bytes (a provider's prompt cache keeps hitting).
func originEnvelope(origin string, attrs map[string]string, body string) string {
	var b strings.Builder
	b.WriteString(`<origin type="`)
	b.WriteString(originValue(origin))
	b.WriteByte('"')
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		if validOriginKey(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteByte(' ')
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(originValue(attrs[k]))
		b.WriteByte('"')
	}
	b.WriteString(">\n")
	b.WriteString(originEscape(strings.TrimRight(body, "\n")))
	b.WriteString("\n</origin>")
	return b.String()
}

// originValue makes a value safe inside a double-quoted attribute: control
// characters dropped, capped, then escaped.
func originValue(v string) string {
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
	if r := []rune(v); len(r) > maxOriginValueLen {
		v = string(r[:maxOriginValueLen])
	}
	return html.EscapeString(v)
}

// validOriginKey: an attribute name is a plain lower-case identifier (keys are
// fixed by each producer; anything else is dropped rather than written).
func validOriginKey(k string) bool {
	if k == "" || k == "type" || len(k) > 32 {
		return false
	}
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}
