package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/internal/providers"
	"github.com/gurcuff91/harness/types"
)

// gatedProvider answers every call with "ok", but blocks each one on gate until it
// is closed — a turn that stays in flight for as long as the test wants.
type gatedProvider struct {
	fakeThinkingProbeProvider
	gate    chan struct{}
	started chan struct{} // receives one value per call that begins
	mu      sync.Mutex
	calls   int
}

func (p *gatedProvider) CompleteStream(ctx context.Context, _ *types.Request, cb types.StreamCallback) (*types.Response, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	select {
	case p.started <- struct{}{}:
	default:
	}
	select {
	case <-p.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	cb(types.StreamEvent{Type: types.StreamTextDelta, Delta: "ok"})
	cb(types.StreamEvent{Type: types.StreamDone})
	return &types.Response{Text: "ok", Message: types.NewAssistantToolCallMessage("ok", "", "", nil)}, nil
}

func newGatedSession(t *testing.T) (*Session, *gatedProvider) {
	t.Helper()
	withCleanProviderRegistry(t)
	var thinking string
	name := "gate-" + strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	p := &gatedProvider{gate: make(chan struct{}), started: make(chan struct{}, 8)}
	p.fakeThinkingProbeProvider = fakeThinkingProbeProvider{name: name, lastThinking: &thinking}
	providers.AddForTest(p)
	a := New(AgentOptions{Store: store.NewInMemoryStore()})
	t.Cleanup(func() { a.Close() })
	sess, err := a.NewSession(t.TempDir(), name+"/fake-model")
	if err != nil {
		t.Fatal(err)
	}
	return sess, p
}

// promptAndWaitWithin runs PromptAndWait with a deadline so a prompt that should have
// been refused but is instead queued behind the running turn FAILS the test within
// seconds, instead of blocking it until go test's own timeout.
func promptAndWaitWithin(t *testing.T, s *Session, d time.Duration, text string, opts ...PromptOption) (string, error, bool) {
	t.Helper()
	type res struct {
		text string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		tx, err := s.PromptAndWait(context.Background(), text, opts...)
		ch <- res{tx, err}
	}()
	select {
	case r := <-ch:
		return r.text, r.err, true
	case <-time.After(d):
		return "", nil, false
	}
}

func texts(s *Session) []string {
	var out []string
	for _, m := range s.AllMessages() {
		if m.Role == types.RoleUser && len(m.Parts) > 0 {
			out = append(out, m.Parts[0].Text)
		}
	}
	return out
}

// A prompt to a busy session is QUEUED and runs after, in order.
func TestABusySessionQueuesPrompts(t *testing.T) {
	sess, p := newGatedSession(t)
	sess.Prompt(context.Background(), "first")
	<-p.started
	if got := sess.Prompt(context.Background(), "second"); got != types.PromptQueued {
		t.Errorf("a plain prompt on a busy session = %v, want PromptQueued", got)
	}
	if sess.FollowUpCount() != 1 {
		t.Errorf("queue depth = %d, want 1", sess.FollowUpCount())
	}
	close(p.gate)
	deadline := time.Now().Add(5 * time.Second)
	for sess.IsBusy() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := texts(sess); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Errorf("history = %v, want both prompts in order", got)
	}
}

// QueuedPrompts lists what waits behind the running turn, in the order it will
// run, with the text, the display text, the origin, the number of images and
// when each arrived. The running prompt is NOT in it, and a copy is returned.
func TestQueuedPromptsListsTheWaitingPromptsInOrder(t *testing.T) {
	sess, p := newGatedSession(t)
	if got := sess.QueuedPrompts(); len(got) != 0 {
		t.Fatalf("an idle session has %d queued prompts", len(got))
	}
	sess.Prompt(context.Background(), "running now")
	<-p.started
	if got := sess.QueuedPrompts(); len(got) != 0 {
		t.Fatalf("the running prompt is listed as queued: %+v", got)
	}

	before := time.Now()
	img := []types.ImageData{{MimeType: "image/png", Base64: "iVBO"}, {MimeType: "image/png", Base64: "iVBP"}}
	sess.Prompt(context.Background(), "second", PromptWithOrigin("slack:C0456"), PromptWithImages(img...))
	time.Sleep(15 * time.Millisecond)
	sess.Prompt(context.Background(), "FULL SKILL BODY", PromptWithOrigin("user"), PromptWithDisplayText("Skill:release"))
	after := time.Now()

	q := sess.QueuedPrompts()
	if len(q) != 2 || len(q) != sess.FollowUpCount() {
		t.Fatalf("queue = %+v, FollowUpCount = %d, want 2 and equal", q, sess.FollowUpCount())
	}
	if q[0].Text != "second" || q[0].Origin != "slack:C0456" || q[0].Images != 2 || q[0].DisplayText != "" {
		t.Errorf("first = %+v", q[0])
	}
	if q[1].Text != "FULL SKILL BODY" || q[1].DisplayText != "Skill:release" || q[1].Origin != "user" || q[1].Images != 0 {
		t.Errorf("second = %+v", q[1])
	}
	for i, e := range q {
		if e.QueuedAt.Before(before) || e.QueuedAt.After(after) || e.QueuedAt.Location() != time.UTC {
			t.Errorf("entry %d queued_at = %v, want UTC within [%v, %v]", i, e.QueuedAt, before, after)
		}
	}
	if !q[0].QueuedAt.Before(q[1].QueuedAt) {
		t.Errorf("arrival times are not in queue order: %v, %v", q[0].QueuedAt, q[1].QueuedAt)
	}

	// The list is a copy: changing it does not touch the queue.
	q[0].Text = "tampered"
	if got := sess.QueuedPrompts(); got[0].Text != "second" {
		t.Errorf("QueuedPrompts returned the live queue: %q", got[0].Text)
	}

	// When the running turn ends, the first waiting prompt STARTS and leaves the list.
	close(p.gate)
	waitFor(t, "the queue to drain", func() bool { return !sess.IsBusy() })
	if got := sess.QueuedPrompts(); len(got) != 0 {
		t.Errorf("after draining, %d prompts still listed: %+v", len(got), got)
	}
}

// A prompt sent with no origin is reported as "user" (the default every prompt
// gets), so a client never has to guess.
func TestQueuedPromptsReportsTheDefaultOriginAsUser(t *testing.T) {
	sess, p := newGatedSession(t)
	sess.Prompt(context.Background(), "running")
	<-p.started
	sess.Prompt(context.Background(), "plain")
	if q := sess.QueuedPrompts(); len(q) != 1 || q[0].Origin != "user" {
		t.Errorf("queue = %+v, want one entry with origin user", q)
	}
	close(p.gate)
	waitFor(t, "drain", func() bool { return !sess.IsBusy() })
}
