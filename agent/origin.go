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
	return html.EscapeString(cleanOriginValue(v))
}

// validOriginKey is types.ValidOriginKey (the one rule).
func validOriginKey(k string) bool { return types.ValidOriginKey(k) }

// cleanOrigin is the origin a prompt is STORED with — the same data the
// envelope will show, so meta, the echo, the queue and the model agree: keys
// that are not types.ValidOriginKey are dropped, values lose their control
// characters and are capped (not escaped: escaping belongs to the envelope),
// and an attribute left empty is dropped. The kind is cleaned the same way but
// stays free text ("user:gus@x" is a legitimate word). The envelope keeps its
// own filter for what never passed here (old history, custom stores).
func cleanOrigin(o types.Origin) types.Origin {
	out := types.Origin{Kind: cleanOriginValue(o.Kind)}
	for k, v := range o.Attrs {
		if !validOriginKey(k) {
			continue
		}
		out = out.With(k, cleanOriginValue(v))
	}
	return out
}

// cleanOriginValue drops control characters and caps a value at
// maxOriginValueLen runes.
func cleanOriginValue(v string) string {
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
	if r := []rune(v); len(r) > maxOriginValueLen {
		v = string(r[:maxOriginValueLen])
	}
	return v
}
