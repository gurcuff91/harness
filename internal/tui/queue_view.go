package tui

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gurcuff91/harness/internal/tui/ansi"
	"github.com/gurcuff91/harness/types"
)

const (
	// queueShown is how many waiting prompts /queue lists; the rest are counted.
	queueShown = 5
	// queueTextMax is the most characters of one prompt /queue shows. The API
	// hands the text over in full; how much to show is the frontend's call.
	queueTextMax = 500
	// queueIndent is the left margin of a prompt's text, under its header.
	queueIndent = "     "
)

// showQueue renders the session's queued prompts in the scrollback.
func (t *TUI) showQueue() {
	if t.view().sessionID == "" {
		t.showWarn("No active session.")
		return
	}
	info, err := t.client.GetSessionInfo(t.view().sessionID)
	if err != nil {
		t.showWarn("queue: " + err.Error())
		return
	}
	width := 80
	if t.tui != nil {
		if w := t.tui.Width(); w > 0 {
			width = w
		}
	}
	t.addRaw(renderQueue(info.Queue, info.Busy, time.Now(), time.Local, width))
}

// renderQueue is the /queue panel for queue (the next prompt first). now and loc
// make it deterministic: the arrival time is shown in loc, the wait is now minus
// the arrival. width is the terminal's: a prompt's text is wrapped to it BEHIND
// its indent, so a long line goes down under the header instead of back to
// column 0. The text of a prompt is its display text when it has one (a skill
// shows as "Skill:name", a sub-agent's reply as one line) and its text otherwise,
// cut to queueTextMax characters with a note saying how many were left out.
func renderQueue(queue []types.QueuedPrompt, busy bool, now time.Time, loc *time.Location, width int) string {
	var b strings.Builder
	if len(queue) == 0 {
		b.WriteString(ansi.Accent(ansi.Bold+"◉ Queue") + "\n\n")
		note := "nothing waiting"
		if !busy {
			note += " · session idle"
		}
		b.WriteString("  " + ansi.Dimmed(note) + "\n")
		return b.String()
	}
	b.WriteString(ansi.Accent(ansi.Bold+fmt.Sprintf("◉ Queue · %d waiting", len(queue))) + "\n")

	shown := queue
	if len(shown) > queueShown {
		shown = shown[:queueShown]
	}
	for i, q := range shown {
		b.WriteString("\n")
		b.WriteString(fmt.Sprintf("  %d  %s  %s  %s  %s\n",
			i+1,
			promptIcon(types.Origin{Kind: q.Origin, Attrs: q.OriginAttrs}, q.Text),
			ansi.Muted(queueOriginLabel(q)),
			ansi.Dimmed(q.QueuedAt.In(loc).Format("15:04:05")),
			ansi.Dimmed("("+queueWaited(now.Sub(q.QueuedAt))+")")))
		text, more := cutText(queueShownText(q), queueTextMax)
		for _, line := range wrapIndented(strings.TrimRight(text, "\n"), width-len(queueIndent)) {
			b.WriteString(queueIndent + ansi.Dimmed(line) + "\n")
		}
		if more > 0 {
			b.WriteString(queueIndent + ansi.Dimmed(fmt.Sprintf("(+%d characters)", more)) + "\n")
		}
		if q.Images > 0 {
			b.WriteString(queueIndent + ansi.Dimmed(fmt.Sprintf("(+%d image%s)", q.Images, plural(q.Images))) + "\n")
		}
	}
	if extra := len(queue) - len(shown); extra > 0 {
		b.WriteString("\n  " + ansi.Dimmed(fmt.Sprintf("… and %d more", extra)) + "\n")
	}
	if busy {
		b.WriteString("\n  " + ansi.Warn("⚙ busy — the first one starts when the current turn ends") + "\n")
	}
	return b.String()
}

// queueShownText is what a frontend shows for a queued prompt: its display text
// when it has one, else the text.
func queueShownText(q types.QueuedPrompt) string {
	if q.DisplayText != "" {
		return q.DisplayText
	}
	return q.Text
}

// queueOriginLabel names where a prompt came from. The person at this terminal
// is "you"; a fired schedule says which one; anything else is its origin's kind.
func queueOriginLabel(q types.QueuedPrompt) string {
	o := types.Origin{Kind: q.Origin, Attrs: q.OriginAttrs}
	if isScheduled(o) || isScheduledPrompt(q.Text) {
		slug := scheduleSlugOf(o)
		if slug == "" {
			slug = legacyScheduledSlug(q.Text)
		}
		if slug != "" {
			return "scheduled · " + slug
		}
		return "scheduled"
	}
	if o.Kind == "" || o.Kind == "user" {
		return "you"
	}
	return o.Kind
}

// legacyScheduledSlug reads the slug out of the <scheduled slug="…"> wrapper
// fired schedules carried in their text before 0.144.0.
func legacyScheduledSlug(text string) string {
	t := strings.TrimLeft(text, " \t\r\n")
	i := strings.Index(t, `slug="`)
	if i < 0 || i > 40 {
		return ""
	}
	rest := t[i+len(`slug="`):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return rest[:j]
}

// queueWaited formats how long a prompt has been waiting: "12s", "2m 05s",
// "1h 03m". Never negative (clocks can disagree by a few milliseconds).
func queueWaited(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int(d.Round(time.Second) / time.Second)
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh %02dm", s/3600, (s%3600)/60)
}

// cutText cuts s to at most max characters (runes, never mid-character) and
// reports how many were left out.
func cutText(s string, max int) (string, int) {
	n := utf8.RuneCountInString(s)
	if n <= max {
		return s, 0
	}
	r := []rune(s)
	return string(r[:max]), n - max
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// wrapIndented wraps text to width columns, keeping its own line breaks. A width
// too small to wrap in (a tiny terminal) falls back to 20 rather than to one
// character per line.
func wrapIndented(text string, width int) []string {
	if width < 20 {
		width = 20
	}
	return ansi.WrapTextWithAnsi(text, width)
}
