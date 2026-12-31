package colleague

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gurcuff91/harness/internal/envelope"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/types"
)

// inbox is one bound id: it accepts messages on the socket and delivers them
// to the session, and it sends each ask's answer back when its turn ends.
type inbox struct {
	c       *Channel
	id      string
	ln      net.Listener
	deliver func(agent.Inbound)
	// sessionName reads the bound session's current name (agent.SessionName
	// on the Listen ctx); answers a ping.
	sessionName func() string
	wg          sync.WaitGroup

	mu     sync.Mutex
	queue  []types.Event
	wake   chan struct{}
	closed bool
	done   chan struct{}

	// the turn being answered: who asked (empty for a reply's turn, which
	// sends nothing back), and its text so far
	asker string
	text  strings.Builder
	err   string
	asked bool // the turn ended with a question (the Ask tool)
}

func newInbox(c *Channel, id string, ln net.Listener, deliver func(agent.Inbound), sessionName func() string) *inbox {
	in := &inbox{c: c, id: id, ln: ln, deliver: deliver, sessionName: sessionName, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go in.pump()
	return in
}

// serve accepts connections until the listener closes.
func (in *inbox) serve() {
	for {
		conn, err := in.ln.Accept()
		if err != nil {
			return
		}
		in.wg.Add(1)
		go func() {
			defer in.wg.Done()
			in.handle(conn)
		}()
	}
}

// handle reads one message and queues it as a prompt of the session.
func (in *inbox) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	var m message
	if err := readLine(conn, &m); err != nil {
		respond(conn, fmt.Errorf("bad message: %v", err))
		return
	}
	if err := checkID(m.From); err != nil {
		respond(conn, err)
		return
	}
	var text, display string
	switch m.Kind {
	case kindPing:
		a := ack{OK: true}
		if in.sessionName != nil {
			a.Name = in.sessionName()
		}
		line, _ := json.Marshal(a)
		_, _ = conn.Write(append(line, '\n'))
		return
	case kindAsk:
		text = escapeBody(strings.TrimSpace(m.Text))
		display = messageDisplay(m.From, "ask", m.Text)
	case kindReply:
		text = escapeBody(strings.TrimSpace(m.Text))
		display = messageDisplay(m.From, "reply", m.Text)
	default:
		respond(conn, fmt.Errorf("unknown message kind %q", m.Kind))
		return
	}
	in.c.logger.Info("colleague", "received", "to", in.id, "from", m.From, "kind", m.Kind)
	in.deliver(agent.Inbound{Text: text, Images: m.Images, Origin: kindOrigin(m.Kind, m.From), Display: display})
	respond(conn, nil)
}

// escapeBody keeps a colleague's text from forging what is not its own (the
// <origin> envelope around it is neutralized by the composer).
var escapeBody = envelope.For(Type)

// kindOrigin is what the channel knows of where a message came from: its
// sender, and reply="true" for a reply — the marker that makes its turn send
// nothing back. The session stamps the kind and this session's own colleague
// id as the conversation.
func kindOrigin(kind, from string) types.Origin {
	o := types.Origin{}.With(types.AttrFrom, from)
	if kind == kindReply {
		o = o.With(types.AttrReply, "true")
	}
	return o
}

// OwnsOrigin implements agent.SenderOrigins: a colleague's QUESTION ({colleague,
// from=<sender>}) belongs to this conversation, also when it was not delivered
// in this run — a schedule that colleague asked for fires back with it, and its
// answer is sent to the colleague. A reply never does (its turn sends nothing
// back, so nothing may be scheduled to it).
func (c *Channel) OwnsOrigin(_ string, origin types.Origin) bool { return askerOf(origin) != "" }

// askerOf is who must get this turn's answer: the sender of an ASK, nobody
// for a reply (that is what makes a loop impossible) or for any other origin.
func askerOf(origin types.Origin) string {
	from := origin.Attr(types.AttrFrom)
	if !origin.Is(Type) || origin.Attr(types.AttrReply) != "" || checkID(from) != nil {
		return ""
	}
	return from
}

// push queues one event of a turn this inbox owns (never blocks).
func (in *inbox) push(e types.Event) {
	in.mu.Lock()
	if in.closed {
		in.mu.Unlock()
		return
	}
	in.queue = append(in.queue, e)
	in.mu.Unlock()
	select {
	case in.wake <- struct{}{}:
	default:
	}
}

// pump consumes the turn events in order and answers each ask.
func (in *inbox) pump() {
	defer close(in.done)
	for {
		in.mu.Lock()
		batch := in.queue
		in.queue = nil
		closed := in.closed
		in.mu.Unlock()
		for _, e := range batch {
			in.handleEvent(e)
		}
		if closed && len(batch) == 0 {
			return
		}
		if len(batch) == 0 {
			<-in.wake
		}
	}
}

func (in *inbox) handleEvent(e types.Event) {
	switch e.Type {
	case types.EventReceivedPrompt, types.EventFollowUpStart:
		in.asker, in.err, in.asked = "", "", false
		in.text.Reset()
		in.asker = askerOf(e.PromptOrigin())
	case types.EventStreamTextDelta:
		in.text.WriteString(e.Delta)
	case types.EventStreamTextEnd, types.EventToolCall:
		// The answer is the turn's FINAL text: text before a tool call was
		// commentary, not the answer.
		if e.Type == types.EventToolCall {
			// Except a question (Ask ends the turn): the text before it is the
			// answer, and the question is part of it.
			if q, err := types.ParseQuestion([]byte(e.ToolArgs)); e.ToolName == types.AskTool && err == nil {
				in.text.WriteString("\n\n" + q.Text())
				in.asked = true
			}
			if in.asked {
				return
			}
			in.text.Reset()
		}
	case types.EventError:
		in.err = e.Message
	case types.EventTurnEnd:
		asker := in.asker
		in.asker = ""
		if asker == "" {
			return
		}
		answer := strings.TrimSpace(in.text.String())
		if in.err != "" {
			answer = strings.TrimSpace(answer + "\n\n[the colleague's turn failed: " + in.err + "]")
		}
		if answer == "" {
			answer = "[the colleague answered nothing]"
		}
		in.sendReply(asker, answer)
	}
}

// repliesSent counts the replies this process tried to send (tests).
var repliesSent atomic.Int64

// sendReply delivers an answer; a colleague that left loses it (logged).
func (in *inbox) sendReply(to, text string) {
	repliesSent.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout+ioTimeout)
	defer cancel()
	err := send(ctx, in.c.socketPath(to), message{Kind: kindReply, From: in.id, Text: text})
	if err != nil {
		if errors.Is(err, errGone) {
			in.c.logger.Info("colleague", "reply_lost", "from", in.id, "to", to, "reason", "not online")
			return
		}
		in.c.logger.Error("colleague", "reply_failed", "from", in.id, "to", to, "error", err.Error())
	}
}

// close stops accepting, waits for in-flight messages and for the queued
// turn events to be handled.
func (in *inbox) close() {
	_ = in.ln.Close()
	in.wg.Wait()
	in.mu.Lock()
	if !in.closed {
		in.closed = true
	}
	in.mu.Unlock()
	select {
	case in.wake <- struct{}{}:
	default:
	}
	<-in.done
}

// messageDisplay is the one line a screen shows for a colleague's message,
// `colleague:<from> ask|reply (N lines)`: the full text stays in the log and goes
// to the model (same rule as a sub-agent's reply).
func messageDisplay(from, kind, text string) string {
	body := strings.TrimSpace(text)
	n := 0
	if body != "" {
		n = strings.Count(body, "\n") + 1
	}
	lines := fmt.Sprintf("%d lines", n)
	if n == 1 {
		lines = "1 line"
	}
	return fmt.Sprintf("%s:%s %s (%s)", Type, from, kind, lines)
}
