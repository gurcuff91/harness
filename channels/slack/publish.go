package slack

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/gurcuff91/harness/types"
)

// typingInterval is how often the typing indicator is repeated while a turn
// works (Slack clears it after ~5 s). A variable for tests.
var typingInterval = 4 * time.Second

// publisher posts the turns of one conversation, in order. Events are queued
// by HandleEvent (which must never block the session) and consumed by one
// goroutine — the same behavior as the frontend's pump: the turn's text is
// accumulated with a typing indicator and posted at every natural cut
// (text_end, before a tool runs, turn_end, max iterations), processed first
// (uploads, mrkdwn, splitting); errors and compaction notices are posted too.
type publisher struct {
	c  *Channel
	id string
	// thread is the ts of the thread this publisher answers ("" = the channel
	// itself): everything it posts — text, uploads, errors, notices — goes
	// there, so a turn's whole answer stays where it was asked.
	thread string

	mu     sync.Mutex
	queue  []types.Event
	wake   chan struct{}
	closed bool
	done   chan struct{}

	buf          strings.Builder
	typingCancel context.CancelFunc
}

func newPublisher(c *Channel, id, thread string) *publisher {
	p := &publisher{c: c, id: id, thread: thread, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go p.run()
	return p
}

// push queues one event without blocking.
func (p *publisher) push(e types.Event) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.queue = append(p.queue, e)
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// close stops the publisher once what is queued has been handled.
func (p *publisher) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
	<-p.done
}

func (p *publisher) run() {
	defer close(p.done)
	defer p.stopTyping()
	ctx := context.Background()
	for {
		p.mu.Lock()
		batch := p.queue
		p.queue = nil
		closed := p.closed
		p.mu.Unlock()
		for _, e := range batch {
			p.handle(ctx, e)
		}
		if closed && len(batch) == 0 {
			return
		}
		if len(batch) == 0 {
			<-p.wake
		}
	}
}

// postTimeout bounds every Slack call a publisher makes, so a stalled Slack
// can never hold a session's Close (which waits for the queue) forever.
var postTimeout = 30 * time.Second

func (p *publisher) handle(parent context.Context, e types.Event) {
	ctx, cancel := context.WithTimeout(parent, postTimeout)
	defer cancel()
	switch e.Type {
	case types.EventTurnStart:
		p.startTyping()
	case types.EventStreamTextDelta:
		p.buf.WriteString(e.Delta)
	case types.EventStreamTextEnd, types.EventToolCall, types.EventMaxIterationsReached:
		p.flush(ctx)
		// A question of the agent: its answers numbered. Slack delivers a button
		// press only to an app with interactivity, and this is a person's account.
		if e.Type == types.EventToolCall && e.ToolName == types.AskTool {
			if q, err := types.ParseQuestion([]byte(e.ToolArgs)); err == nil {
				p.post(ctx, q.Text())
			}
		}
	case types.EventTurnEnd:
		p.flush(ctx)
		p.stopTyping()
	case types.EventCompactStart:
		p.post(ctx, "🗜 Context almost full — compacting automatically…")
	case types.EventCompactEnd:
		p.post(ctx, "✅ Conversation compacted.")
	case types.EventStop:
		p.stopTyping()
	case types.EventError:
		p.buf.Reset()
		p.stopTyping()
		if e.Message != "" || len(e.Details) > 0 {
			p.post(ctx, formatError(e.Message, e.Details))
		}
	}
}

// flush posts the accumulated text (uploading the files it asks for).
func (p *publisher) flush(ctx context.Context) {
	text := strings.TrimSpace(p.buf.String())
	p.buf.Reset()
	if text == "" {
		return
	}
	paths, clean := extractUploads(text)
	if len(paths) == 0 {
		p.post(ctx, clean)
		return
	}
	comment := toMrkdwn(clean)
	for i, path := range paths {
		c := ""
		if i == 0 {
			c = comment
		}
		if err := p.uploadFile(ctx, path, c); err != nil {
			p.c.logger.Error("slack-channel", "upload_file", "channel", p.id, "path", path, "error", err.Error())
			if i == 0 && comment != "" {
				p.post(ctx, clean)
			}
			p.post(ctx, "⚠️ Couldn't upload file: "+path)
		}
	}
}

// post sends text (CommonMark → mrkdwn, split to Slack's size limit).
func (p *publisher) post(ctx context.Context, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	for _, chunk := range splitMessage(toMrkdwn(text)) {
		if err := p.postChunk(ctx, chunk); err != nil {
			p.c.logger.Error("slack-channel", "post", "channel", p.id, "thread", p.thread, "error", err.Error())
		}
	}
	p.c.logger.Info("slack-channel", "reply", "channel", p.id, "text", oneLine(text, 200))
}

func (p *publisher) startTyping() {
	if p.typingCancel != nil {
		return
	}
	tctx, cancel := context.WithCancel(context.Background())
	p.typingCancel = cancel
	go func() {
		p.c.sendTyping(p.id)
		t := time.NewTicker(typingInterval)
		defer t.Stop()
		for {
			select {
			case <-tctx.Done():
				return
			case <-t.C:
				p.c.sendTyping(p.id)
			}
		}
	}()
}

func (p *publisher) stopTyping() {
	if p.typingCancel != nil {
		p.typingCancel()
		p.typingCancel = nil
	}
}

// postChunk posts one chunk in the thread of this publisher. A thread that no
// longer exists (its root was deleted) must not swallow the answer: it goes to
// the channel instead, and the line in the log says so.
func (p *publisher) postChunk(ctx context.Context, text string) error {
	err := p.c.bot.PostMessageInThread(ctx, p.id, p.thread, text)
	if err != nil && p.thread != "" && errors.Is(err, ErrThreadNotFound) {
		p.c.logger.Warn("slack-channel", "thread_gone", "channel", p.id, "thread", p.thread, "action", "posting in the channel")
		return p.c.bot.PostMessage(ctx, p.id, text)
	}
	return err
}

// uploadFile uploads a file into the thread of this publisher, with the same
// fallback to the channel.
func (p *publisher) uploadFile(ctx context.Context, path, comment string) error {
	err := p.c.bot.UploadFileInThread(ctx, p.id, p.thread, path, comment)
	if err != nil && p.thread != "" && errors.Is(err, ErrThreadNotFound) {
		p.c.logger.Warn("slack-channel", "thread_gone", "channel", p.id, "thread", p.thread, "action", "uploading to the channel")
		return p.c.bot.UploadFile(ctx, p.id, path, comment)
	}
	return err
}
