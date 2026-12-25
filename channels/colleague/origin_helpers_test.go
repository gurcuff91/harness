package colleague

import (
	"html"
	"regexp"
	"strings"

	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/types"
)

var originOpen = regexp.MustCompile(`^<origin type="([^"]*)"((?: [a-z0-9_]+="[^"]*")*)>\n`)
var originAttr = regexp.MustCompile(` ([a-z0-9_]+)="([^"]*)"`)

// parseOrigin splits a prompt the model received into its envelope's type, its
// attributes and the body. A text without an envelope is all body.
func parseOrigin(s string) (kind string, attrs map[string]string, body string) {
	m := originOpen.FindStringSubmatch(s)
	if m == nil {
		return "", nil, s
	}
	attrs = map[string]string{}
	for _, a := range originAttr.FindAllStringSubmatch(m[2], -1) {
		attrs[a[1]] = html.UnescapeString(a[2])
	}
	return html.UnescapeString(m[1]), attrs, strings.TrimSuffix(s[len(m[0]):], "\n</origin>")
}

// isAsk / isReply: a prompt echo is a colleague's question / reply from id.
func isAsk(e types.Event, from string) bool {
	o := e.PromptOrigin()
	return o.Is(Type) && o.Attr(types.AttrFrom) == from && o.Attr(types.AttrReply) == ""
}

func isReply(e types.Event, from string) bool {
	o := e.PromptOrigin()
	return o.Is(Type) && o.Attr(types.AttrFrom) == from && o.Attr(types.AttrReply) == "true"
}

// storedText is the full text of the last stored user message whose origin
// matches: the echo only shows the one-line display, the log keeps everything.
func storedText(s *agent.Session, match func(types.Origin) bool) string {
	var text string
	for _, m := range s.AllMessages() {
		if m.Role != types.RoleUser || m.Meta == nil || len(m.Parts) == 0 {
			continue
		}
		if match(types.Origin{Kind: m.Meta.Origin, Attrs: m.Meta.OriginAttrs}) {
			text = m.Parts[0].Text
		}
	}
	return text
}
