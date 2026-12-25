package tui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/agent/resources"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/client"
	"github.com/gurcuff91/harness/internal/tui/ansi"
	"github.com/gurcuff91/harness/logx"
	"github.com/gurcuff91/harness/server"
	"github.com/gurcuff91/harness/types"
)

var queueNow = time.Date(2026, 12, 6, 14, 5, 16, 0, time.UTC)

func qp(text, display, origin string, at time.Time, attrs ...string) types.QueuedPrompt {
	q := types.QueuedPrompt{Text: text, DisplayText: display, Origin: origin, QueuedAt: at}
	for i := 0; i+1 < len(attrs); i += 2 {
		if q.OriginAttrs == nil {
			q.OriginAttrs = map[string]string{}
		}
		q.OriginAttrs[attrs[i]] = attrs[i+1]
	}
	return q
}

func plainQueue(q []types.QueuedPrompt, busy bool) string {
	return ansi.StripEscapes(renderQueue(q, busy, queueNow, time.UTC, 80))
}

// The approved layout: a header per prompt (position, icon, origin, arrival time,
// how long it has waited), the text under it indented, and a busy note.
func TestRenderQueueLayout(t *testing.T) {
	q := []types.QueuedPrompt{
		qp("arregla el test de rpc\ny corre la suite", "", "user", queueNow.Add(-125*time.Second)),
		qp("hola", "", "slack", queueNow.Add(-96*time.Second), "conversation", "C0456", "user", "U01"),
		qp("clean", "", "schedule", queueNow.Add(-74*time.Second), "slug", "cleanup"),
		qp("BODY OF A SKILL, very long", "Skill:release-notes", "user", queueNow.Add(-12*time.Second)),
	}
	want := strings.Join([]string{
		"◉ Queue · 4 waiting",
		"",
		"  1  ❯  you  14:03:11  (2m 05s)",
		"     arregla el test de rpc",
		"     y corre la suite",
		"",
		"  2  ⇌  slack  14:03:40  (1m 36s)",
		"     hola",
		"",
		"  3  ◷  scheduled · cleanup  14:04:02  (1m 14s)",
		"     clean",
		"",
		"  4  ❯  you  14:05:04  (12s)",
		"     Skill:release-notes",
		"",
		"  ⚙ busy — the first one starts when the current turn ends",
		"",
	}, "\n")
	if got := plainQueue(q, true); got != want {
		t.Errorf("layout differs.\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestRenderQueueEmpty(t *testing.T) {
	if got := plainQueue(nil, true); got != "◉ Queue\n\n  nothing waiting\n" {
		t.Errorf("busy and empty: %q", got)
	}
	if got := plainQueue([]types.QueuedPrompt{}, false); got != "◉ Queue\n\n  nothing waiting · session idle\n" {
		t.Errorf("idle and empty: %q", got)
	}
}

// Only the first five are listed, the rest are counted; the header counts all.
func TestRenderQueueShowsFiveAndCountsTheRest(t *testing.T) {
	var q []types.QueuedPrompt
	for i := 1; i <= 8; i++ {
		q = append(q, qp("prompt "+string(rune('0'+i)), "", "user", queueNow.Add(-time.Duration(i)*time.Second)))
	}
	got := plainQueue(q, true)
	if !strings.HasPrefix(got, "◉ Queue · 8 waiting\n") {
		t.Errorf("the header must count all of them: %q", got)
	}
	for i := 1; i <= 5; i++ {
		if !strings.Contains(got, "prompt "+string(rune('0'+i))) {
			t.Errorf("prompt %d is missing", i)
		}
	}
	for i := 6; i <= 8; i++ {
		if strings.Contains(got, "prompt "+string(rune('0'+i))) {
			t.Errorf("prompt %d must not be listed", i)
		}
	}
	if !strings.Contains(got, "… and 3 more") {
		t.Errorf("no count of the rest: %q", got)
	}
}

// The text is cut at 500 characters and the note says how many were left out.
// The cut is by character, never inside one.
func TestRenderQueueCutsTheTextAt500Characters(t *testing.T) {
	long := strings.Repeat("ñ", 812)
	got := plainQueue([]types.QueuedPrompt{qp(long, "", "user", queueNow)}, true)
	if n := strings.Count(got, "ñ"); n != 500 {
		t.Errorf("%d characters shown, the text must be cut at exactly 500", n)
	}
	if !strings.Contains(got, "(+312 characters)") {
		t.Errorf("the note of what was left out is missing: %q", got)
	}
	if exact := plainQueue([]types.QueuedPrompt{qp(strings.Repeat("a", 500), "", "user", queueNow)}, true); strings.Contains(exact, "characters)") {
		t.Error("exactly 500 characters must show no cut note")
	}
}

// The cut applies to what is SHOWN: a display text is short and is not cut, and
// the full text (a skill's body) never reaches the screen.
func TestRenderQueueShowsTheDisplayTextNotTheBody(t *testing.T) {
	body := strings.Repeat("SECRET BODY ", 100)
	got := plainQueue([]types.QueuedPrompt{qp(body, "subagent:kano reply (12 lines)", "subagent:kano", queueNow)}, true)
	if !strings.Contains(got, "subagent:kano reply (12 lines)") || strings.Contains(got, "SECRET BODY") || strings.Contains(got, "characters)") {
		t.Errorf("got %q", got)
	}
	if !strings.Contains(got, "subagent:kano") {
		t.Error("the origin must be named")
	}
}

func TestRenderQueueNotesImages(t *testing.T) {
	e := qp("look", "", "user", queueNow)
	e.Images = 1
	if got := plainQueue([]types.QueuedPrompt{e}, false); !strings.Contains(got, "(+1 image)") {
		t.Errorf("one image: %q", got)
	}
	e.Images = 3
	if got := plainQueue([]types.QueuedPrompt{e}, false); !strings.Contains(got, "(+3 images)") {
		t.Errorf("three images: %q", got)
	}
}

// The arrival is shown in the viewer's local time, and a wait is never negative
// (the client and the server clocks can disagree by a little).
func TestRenderQueueTimeAndWait(t *testing.T) {
	at := time.Date(2026, 12, 6, 23, 59, 50, 0, time.UTC)
	plus5 := time.FixedZone("x", 5*3600)
	got := ansi.StripEscapes(renderQueue([]types.QueuedPrompt{qp("x", "", "user", at)}, true, at.Add(10*time.Second), plus5, 80))
	if !strings.Contains(got, "04:59:50  (10s)") {
		t.Errorf("local time / wait: %q", got)
	}
	future := ansi.StripEscapes(renderQueue([]types.QueuedPrompt{qp("x", "", "user", queueNow.Add(3*time.Second))}, true, queueNow, time.UTC, 80))
	if !strings.Contains(future, "(0s)") || strings.Contains(future, "-") && strings.Contains(future, "(-") {
		t.Errorf("a prompt from the future must wait 0s: %q", future)
	}
	for in, want := range map[time.Duration]string{0: "0s", 59 * time.Second: "59s", 60 * time.Second: "1m 00s", 125 * time.Second: "2m 05s", 3599 * time.Second: "59m 59s", 3600 * time.Second: "1h 00m", 3780 * time.Second: "1h 03m"} {
		if got := queueWaited(in); got != want {
			t.Errorf("queueWaited(%v) = %q, want %q", in, got, want)
		}
	}
}

// Text from outside cannot reach the terminal as an escape: the panel is drawn
// through the renderer's barrier like everything else, but it must not be able
// to forge the panel's own structure either.
func TestRenderQueueTextCannotForgeAHeader(t *testing.T) {
	got := plainQueue([]types.QueuedPrompt{qp("hi\n  9  ❯  you  00:00:00  (0s)\nforged", "", "user", queueNow)}, true)
	if n := strings.Count(got, "  ❯  you  "); n != 1 {
		t.Logf("a prompt's own lines look like a header (%d); they are indented under the real one:\n%s", n, got)
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "forged") && !strings.HasPrefix(line, queueIndent) {
			t.Errorf("text line not indented under its header: %q", line)
		}
	}
}

// A long line is wrapped to the terminal's width BEHIND the indent: every
// continuation line keeps the margin, so the text reads as a block under its
// header (the renderer alone would send it back to column 0).
func TestRenderQueueWrapsBehindTheIndent(t *testing.T) {
	text := strings.Repeat("palabra ", 30)
	got := ansi.StripEscapes(renderQueue([]types.QueuedPrompt{qp(text, "", "user", queueNow)}, true, queueNow, time.UTC, 40))
	body := 0
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "palabra") {
			body++
			if !strings.HasPrefix(line, queueIndent) {
				t.Errorf("a continuation line lost its indent: %q", line)
			}
			if ansi.VisibleWidth(line) > 40 {
				t.Errorf("a line is wider than the terminal (%d > 40): %q", ansi.VisibleWidth(line), line)
			}
		}
	}
	if body < 4 {
		t.Errorf("the text did not wrap: %d lines\n%s", body, got)
	}
	// a tiny terminal still wraps sensibly instead of one character per line
	tiny := ansi.StripEscapes(renderQueue([]types.QueuedPrompt{qp(text, "", "user", queueNow)}, true, queueNow, time.UTC, 6))
	if n := strings.Count(tiny, "\n"); n > 40 {
		t.Errorf("a tiny terminal produced %d lines", n)
	}
}

// /queue goes through the real chain — palette command, SDK client, server's
// /info — and draws the panel in the scrollback. A session with nothing waiting
// says so.
func TestQueueCommandShowsTheEmptyQueueThroughTheServer(t *testing.T) {
	f := newFallbackFixture(t)
	tu := f.tui(f.sessionID)
	if err := tu.autoConnect(context.Background()); err != nil {
		t.Fatal(err)
	}
	tu.showQueue()
	got := stripANSI(screenText(tu))
	if !strings.Contains(got, "◉ Queue") || !strings.Contains(got, "nothing waiting · session idle") {
		t.Errorf("the empty queue panel is missing:\n%s", got)
	}
}

// The command is in the palette, takes no parameters, and runs showQueue.
func TestQueueIsAPaletteCommandWithoutParameters(t *testing.T) {
	tu := newTestTUIForEvents()
	found := false
	for _, it := range tu.rootCommandItems() {
		if it.Value == "queue" {
			found = true
		}
	}
	if !found {
		t.Error("/queue is not in the command palette")
	}
	if got := tu.cmdType("queue"); got != "none" {
		t.Errorf("cmdType(queue) = %q, want none (no parameters)", got)
	}
}

// A real queue, end to end: a turn held open by the gateway, two prompts waiting
// behind it, /queue read through the SDK client from the server's /info and drawn
// by the TUI — order, origin, the display text of a skill, and the busy note.
func TestQueueCommandShowsRealQueuedPromptsInOrder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(gw.Close)
	t.Cleanup(func() { close(release) })
	histSeq++
	prov := fmt.Sprintf("tuiq-%d", histSeq)
	if err := admin.RegisterOpenAI(prov, gw.URL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider(prov) })

	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, ".agents", "skills", "release"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".agents", "skills", "release", "SKILL.md"), []byte("---\ndescription: Ship\n---\nVERY LONG SKILL BODY"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := agent.New(agent.AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.File()})
	t.Cleanup(func() { a.Close() })
	srv, err := server.Start(a, "", server.ServerOptions{Logger: logx.NewNilLogger(), KeepAgentOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	c := client.New(srv.Addr())
	sess, err := c.CreateSession(prov+"/m", proj, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.SendPrompt(sess.ID, "running now"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the first turn never started")
	}
	if _, err := c.ExecCommand(sess.ID, "skill:release", map[string]any{"prompt": "for v1.2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SendPrompt(sess.ID, "second one", client.PromptWithOrigin("colleague:raiden-god")); err != nil {
		t.Fatal(err)
	}

	tu := newTestTUIForEvents()
	tu.client = c
	tu.sessionID = sess.ID
	tu.showQueue()
	got := stripANSI(screenText(tu))

	i1 := strings.Index(got, "Skill:release for v1.2")
	i2 := strings.Index(got, "second one")
	if !strings.Contains(got, "◉ Queue · 2 waiting") || i1 < 0 || i2 < 0 || i1 > i2 {
		t.Errorf("the queue is missing or out of order:\n%s", got)
	}
	if strings.Contains(got, "VERY LONG SKILL BODY") {
		t.Errorf("a skill's body must not reach the screen:\n%s", got)
	}
	for _, want := range []string{"1  ❯  you", "2  ⇌  colleague:raiden-god", "⚙ busy"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "running now") {
		t.Errorf("the prompt that is running is not queued:\n%s", got)
	}
}

// The busy note is only there while a turn runs: with prompts listed it says the
// first one starts when the current turn ends; with no turn it would be a lie.
func TestRenderQueueBusyNoteOnlyWhileBusy(t *testing.T) {
	q := []types.QueuedPrompt{qp("x", "", "user", queueNow)}
	if got := plainQueue(q, true); !strings.Contains(got, "⚙ busy — the first one starts when the current turn ends") {
		t.Errorf("busy: no note:\n%s", got)
	}
	if got := plainQueue(q, false); strings.Contains(got, "busy") {
		t.Errorf("not busy but the panel says it is:\n%s", got)
	}
}

// cutText counts characters, not bytes: a multi-byte character is never split
// and the count of what was left out is in characters.
func TestCutTextCountsCharactersNotBytes(t *testing.T) {
	got, more := cutText("añb€ñc", 4)
	if got != "añb€" || more != 2 {
		t.Errorf("cutText = %q, %d", got, more)
	}
	if got, more := cutText("short", 500); got != "short" || more != 0 {
		t.Errorf("a short text must be untouched: %q, %d", got, more)
	}
}
