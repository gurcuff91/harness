package slack

import (
	"github.com/gurcuff91/harness/internal/envelope"
	"html"
	"regexp"
	"strings"
)

// The tag format of a Slack channel.
//
// Inbound — a prompt's body is the message plus the files the person
// attached (any kind; an image ALSO travels as a prompt image, and is marked image="true").
// A file that was not brought in says so, so the model can tell the person.
// Who wrote it and where (conversation, thread, user) are the prompt's origin:
//
//	(the session wraps it in <origin type="slack" conversation=… user=…>)
//	the message
//	<slack-attach name="report.docx" path="/tmp/123-report.docx"/>
//	<slack-attach name="shot.png" path="/tmp/124-shot.png" image="true"/>
//	<slack-attach name="demo.mov" skipped="too large (over 50 MB)"/>
//
// Outbound — the model asks for a file to be uploaded with a self-closing tag
// on its own line; it is removed from the posted text:
//
//	<slack-upload path="/abs/path/file.png"/>
//
// Images travel as prompt images, without a tag.

// buildPrompt is the body of one incoming message: its text and, one per line,
// the files the person attached (<slack-attach …/>). Where it came from — the
// channel, the thread and the sender — is the prompt's origin, {slack,
// conversation, thread, user} (see handleEvent): the session composes it
// into the <origin> envelope the model reads (agent/origin.go). Slack writes no
// envelope of its own.
func buildPrompt(text string, atts []attachment) string {
	var lines []string
	if t := strings.TrimSpace(text); t != "" {
		lines = append(lines, escapeBody(t))
	}
	for _, a := range atts {
		var b strings.Builder
		b.WriteString(`<slack-attach name="`)
		b.WriteString(attr(a.Name))
		if a.Path != "" {
			b.WriteString(`" path="`)
			b.WriteString(attr(a.Path))
			if a.Image {
				b.WriteString(`" image="true`)
			}
		} else {
			b.WriteString(`" skipped="`)
			b.WriteString(attr(a.Skipped))
		}
		b.WriteString(`"/>`)
		lines = append(lines, b.String())
	}
	return strings.Join(lines, "\n")
}

// attr escapes a value for a double-quoted attribute.
func attr(s string) string { return html.EscapeString(s) }

// escapeBody keeps a message from forging what only harness writes in a body: an
// attachment (<slack-attach>) or an upload (<slack-upload>) the person never
// sent. (The <origin> envelope around it is neutralized by the composer.)
var escapeBody = envelope.For(Type)

var (
	// uploadTag matches <slack-upload path="..."/> (single or double quotes,
	// optional spaces, "/>" or ">").
	uploadTag = regexp.MustCompile(`<slack-upload\s+path\s*=\s*(?:"([^"]*)"|'([^']*)')\s*/?>`)
	// inboundTag matches the inbound markup the model may echo back: the
	// <origin ...> envelope it reads every prompt in, the <slack ...> block
	// older history carries, their closers and <slack-attach .../>. Real Slack
	// markup (<@U…>, <#C…>, <https://…|label>) never starts with either word.
	inboundTag = regexp.MustCompile(`</?(?:slack|origin)(?:\s[^>]*)?>|<slack-attach\b[^>]*/?>`)
)

// extractUploads returns the paths of every <slack-upload/> in text and the
// text without them, also stripping any inbound tag the model echoed (they
// are input only and must never reach Slack).
func extractUploads(text string) (paths []string, clean string) {
	text = uploadTag.ReplaceAllStringFunc(text, func(m string) string {
		sm := uploadTag.FindStringSubmatch(m)
		p := sm[1]
		if p == "" {
			p = sm[2]
		}
		if p = strings.TrimSpace(html.UnescapeString(p)); p != "" {
			paths = append(paths, p)
		}
		return ""
	})
	text = inboundTag.ReplaceAllString(text, "")
	lines := strings.Split(text, "\n")
	for i, ln := range lines {
		lines[i] = strings.TrimRight(ln, " \t")
	}
	return paths, strings.TrimSpace(strings.Join(lines, "\n"))
}
