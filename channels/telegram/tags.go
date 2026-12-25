package telegram

import (
	"github.com/gurcuff91/harness/internal/envelope"
	"html"
	"regexp"
	"strings"
)

// The tag format of the Telegram channel.
//
// Inbound — a prompt's body is the message plus the files the person attached
// (any kind; an image ALSO travels as a
// prompt image, and is marked image="true"). A file that was not brought in
// says so. The chat and the sender are the prompt's origin:
//
//	(the session wraps it in <origin type="telegram" chat=… user=…>)
//	the message
//	<telegram-attach name="report.pdf" path="/tmp/123-report.pdf"/>
//	<telegram-attach name="photo.jpg" path="/tmp/124-photo.jpg" image="true"/>
//	<telegram-attach name="movie.mp4" skipped="too large (over 20 MB)"/>
//
// Outbound — the model asks for a file to be sent with a self-closing tag on
// its own line; it is removed from the posted text:
//
//	<telegram-upload path="/abs/path/file.png"/>

// attachment is one file of an incoming message (see the format above).
type attachment struct {
	Name    string
	Path    string
	Skipped string
	Image   bool
}

// buildPrompt is the body of one incoming message: its text and, one per line,
// the files the person sent (<telegram-attach …/>). Where it came from — the
// bot, the chat and the sender — is the prompt's origin, {telegram,
// conversation, chat, user} (see handleUpdate): the session composes it into the
// <origin> envelope the model reads. Telegram writes no envelope of its own.
func buildPrompt(text string, atts []attachment) string {
	var lines []string
	if t := strings.TrimSpace(text); t != "" {
		lines = append(lines, escapeBody(t))
	}
	for _, a := range atts {
		var b strings.Builder
		b.WriteString(`<telegram-attach name="`)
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

func attr(s string) string { return html.EscapeString(s) }

// escapeBody keeps a message from forging what only harness writes in a body: an
// attachment (<telegram-attach>) or an upload (<telegram-upload>) the person
// never sent. (The <origin> envelope around it is neutralized by the composer.)
var escapeBody = envelope.For(Type)

var (
	// uploadTag matches <telegram-upload path="..."/> (either quotes, "/>" or ">").
	uploadTag = regexp.MustCompile(`<telegram-upload\s+path\s*=\s*(?:"([^"]*)"|'([^']*)')\s*/?>`)
	// inboundTag matches the inbound markup the model may echo back: the
	// <origin ...> envelope, the <telegram ...> block of older history, and
	// <telegram-attach .../>.
	inboundTag = regexp.MustCompile(`</?(?:telegram|origin)(?:\s[^>]*)?>|<telegram-attach\b[^>]*/?>`)
)

// extractUploads returns the paths of every <telegram-upload/> in text and the
// text without them, also stripping inbound tags the model echoed.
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
	out := strings.Join(lines, "\n")
	for strings.Contains(out, "\n\n\n") {
		out = strings.ReplaceAll(out, "\n\n\n", "\n\n")
	}
	return paths, strings.TrimSpace(out)
}
