package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/gurcuff91/harness/agent/schedule"
	"github.com/gurcuff91/harness/types"
)

func og(kind string, kv ...string) types.Origin {
	o := types.Origin{Kind: kind}
	for i := 0; i+1 < len(kv); i += 2 {
		o = o.With(kv[i], kv[i+1])
	}
	return o
}

// A turn belongs to a bound conversation when its kind is the channel's type
// and its conversation attribute is the conversation's id — compared whole,
// never as a prefix: "ONEX" is not "ONE", "ON" is not "ONE", another kind with
// the same id is not it, and a sub-conversation (a chat, a thread) is just
// another attribute of the same conversation.
func TestRoutingComparesKindAndConversationAttribute(t *testing.T) {
	ch := newFakeChannel("fake")
	a, model, _ := channelAgent(t, ch)
	sess, err := a.NewSession(t.TempDir(), model, SessionWithChannels(types.InputChannel{Type: "fake", Ref: "one"}))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	for name, c := range map[string]struct {
		o    types.Origin
		want bool
	}{
		"the conversation":            {og("fake", "conversation", "ONE"), true},
		"a sub-conversation of it":    {og("fake", "conversation", "ONE", "chat", "7"), true},
		"another id sharing a prefix": {og("fake", "conversation", "ONEX"), false},
		"a prefix of the id":          {og("fake", "conversation", "ON"), false},
		"another kind, same id":       {og("other", "conversation", "ONE"), false},
		"no conversation attribute":   {og("fake"), false},
		"the person":                  {og("user"), false},
		"nothing":                     {types.Origin{}, false},
		"an old concatenated string":  {og("fake:ONE"), false},
	} {
		if got := sess.channels.listensTo(c.o); got != c.want {
			t.Errorf("%s: listensTo(%v) = %v, want %v", name, c.o, got, c.want)
		}
	}
	// a turn of a sub-conversation reaches the channel; one of another id does not
	before := len(ch.eventsOf("ONE"))
	if _, err := sess.PromptAndWait(context.Background(), "hi", PromptWithOrigin("fake", Attr("conversation", "ONE"), Attr("chat", "7"))); err != nil {
		t.Fatal(err)
	}
	evs := ch.eventsOf("ONE")[before:]
	if len(evs) == 0 || evs[0].Origin != "fake" || evs[0].OriginAttrs["chat"] != "7" || evs[len(evs)-1].Type != types.EventTurnEnd {
		t.Fatalf("the sub-conversation's turn did not reach the channel: %+v", evs)
	}
	before = len(ch.eventsOf("ONE"))
	if _, err := sess.PromptAndWait(context.Background(), "hi", PromptWithOrigin("fake", Attr("conversation", "ONEX"))); err != nil {
		t.Fatal(err)
	}
	if n := len(ch.eventsOf("ONE")) - before; n != 0 {
		t.Errorf("an unrelated conversation reached the channel (%d events)", n)
	}
}

// scheduleOrigin records the turn's origin only when it is a channel
// conversation the session listens to; never the person's, an unrelated one, or
// one outside a turn.
func TestScheduleOriginIsTheTurnsChannelConversation(t *testing.T) {
	ch := newFakeChannel("fake")
	a, model, _ := channelAgent(t, ch)
	sess, err := a.NewSession(t.TempDir(), model, SessionWithChannels(types.InputChannel{Type: "fake", Ref: "one"}))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	for name, c := range map[string]struct {
		o    types.Origin
		want types.Origin
	}{
		"the conversation":     {og("fake", "conversation", "ONE"), og("fake", "conversation", "ONE")},
		"a sub-conversation":   {og("fake", "conversation", "ONE", "chat", "7"), og("fake", "conversation", "ONE", "chat", "7")},
		"another conversation": {og("fake", "conversation", "OTHER"), types.Origin{}},
		"the person":           {og("user"), types.Origin{}},
		"a schedule":           {og("schedule", "slug", "x"), types.Origin{}},
	} {
		sess.emit(types.Event{Type: types.EventReceivedPrompt, Origin: c.o.Kind, OriginAttrs: c.o.Attrs})
		if got := sess.scheduleOrigin(); !got.Equal(c.want) {
			t.Errorf("%s: scheduleOrigin = %v, want %v", name, got, c.want)
		}
		sess.emit(types.Event{Type: types.EventTurnEnd})
		if got := sess.scheduleOrigin(); !got.IsZero() {
			t.Errorf("after turn_end: %v", got)
		}
	}
}

// A schedule created from a channel conversation fires back INTO it (the
// channel gets the turn), wrapped as scheduled; one without an origin, or
// whose conversation the session no longer listens to, fires with the
// session's own (default) origin — the <scheduled> wrapper says what it is.
func TestAFiredScheduleGoesBackToItsChannel(t *testing.T) {
	ch := newFakeChannel("fake")
	a, model, _ := channelAgent(t, ch)
	sess, err := a.NewSession(t.TempDir(), model, SessionWithChannels(types.InputChannel{Type: "fake", Ref: "one"}))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var prompts []types.Event
	var mu = make(chan struct{}, 1)
	mu <- struct{}{}
	sess.Subscribe(func(e types.Event) {
		if e.Type == types.EventReceivedPrompt || e.Type == types.EventFollowUpStart {
			<-mu
			prompts = append(prompts, e)
			mu <- struct{}{}
		}
	})
	snapshot := func() []types.Event {
		<-mu
		defer func() { mu <- struct{}{} }()
		return append([]types.Event(nil), prompts...)
	}

	before := len(ch.eventsOf("ONE"))
	a.fireScheduledPrompt(schedule.Schedule{Slug: "standup", Prompt: "post the standup", Owner: sess.ID(), Origin: og("fake", "conversation", "ONE", "chat", "chat-7")})
	waitFor(t, "the turn reaches the channel", func() bool {
		evs := ch.eventsOf("ONE")[before:]
		return len(evs) > 0 && evs[len(evs)-1].Type == types.EventTurnEnd
	})
	// Routed back to its channel: the turn's origin IS that conversation (the
	// channel publishes the reply), and the stored text is the schedule's own.
	p := snapshot()
	if len(p) != 1 || p[0].Origin != "fake" || p[0].OriginAttrs["chat"] != "chat-7" || p[0].OriginAttrs["schedule"] != "standup" || p[0].Output != "post the standup" {
		t.Fatalf("fired prompt = %+v", p)
	}

	// Not routed back (no origin, or a conversation the session no longer listens
	// to): the origin is "schedule:<slug>", never "user" — a schedule must not run
	// with the person's authority by default (v0.141.2).
	a.fireScheduledPrompt(schedule.Schedule{Slug: "plain", Prompt: "x", Owner: sess.ID()})
	waitFor(t, "second fire", func() bool { return len(snapshot()) == 2 })
	a.fireScheduledPrompt(schedule.Schedule{Slug: "gone", Prompt: "y", Owner: sess.ID(), Origin: og("fake", "conversation", "OTHER")})
	waitFor(t, "third fire", func() bool { return len(snapshot()) == 3 })
	p = snapshot()
	if p[1].Origin != "schedule" || p[1].OriginAttrs["slug"] != "plain" || p[2].Origin != "schedule" || p[2].OriginAttrs["slug"] != "gone" {
		t.Errorf("fallback origins = %q, %q", p[1].Origin, p[2].Origin)
	}
	// Where each was asked from survives as an attribute of the stored message:
	// the person's own carries no from; the one from a conversation no longer
	// bound STILL carries it — that is what tells the model whose authority it
	// runs with. (The envelope is composed from these: origin_test.go.)
	var plainMeta, goneMeta, backMeta *types.MessageMeta
	for _, m := range sess.AllMessages() {
		if m.Role != types.RoleUser || m.Meta == nil {
			continue
		}
		switch {
		case m.Meta.Origin == "schedule" && m.Meta.OriginAttrs["slug"] == "plain":
			plainMeta = m.Meta
		case m.Meta.Origin == "schedule" && m.Meta.OriginAttrs["slug"] == "gone":
			goneMeta = m.Meta
		case m.Meta.Origin == "fake":
			backMeta = m.Meta
		}
	}
	if plainMeta == nil || plainMeta.OriginAttrs["from"] != "" {
		t.Errorf("the person's own schedule carries a from: %+v", plainMeta)
	}
	if goneMeta == nil || goneMeta.OriginAttrs["from"] != "fake conversation=OTHER" {
		t.Errorf("a schedule from a conversation no longer bound lost its from: %+v", goneMeta)
	}
	if backMeta == nil || backMeta.OriginAttrs["schedule"] != "standup" {
		t.Errorf("a schedule routed back must say it was a schedule: %+v", backMeta)
	}
}

// The Schedule tool stores the origin the session gives it.
func TestTheScheduleToolStoresTheTurnsOrigin(t *testing.T) {
	ch := newFakeChannel("fake")
	a, model, _ := channelAgent(t, ch)
	a.opts.EnableScheduler = true
	st, err := schedule.Open()
	if err != nil {
		t.Fatal(err)
	}
	a.schedStore = st
	sess, err := a.NewSession(t.TempDir(), model, SessionWithChannels(types.InputChannel{Type: "fake", Ref: "one"}))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	sess.emit(types.Event{Type: types.EventReceivedPrompt, Origin: "fake", OriginAttrs: map[string]string{"conversation": "ONE", "chat": "chat-7"}})
	if _, _, err := sess.tools.Run(context.Background(), "Schedule", json.RawMessage(`{"slug":"s1","cron":"@daily","prompt":"p"}`)); err != nil {
		t.Fatal(err)
	}
	sess.emit(types.Event{Type: types.EventTurnEnd})
	for _, sc := range a.schedStore.List() {
		if sc.Slug == "s1" {
			if !sc.Origin.Equal(og("fake", "conversation", "ONE", "chat", "chat-7")) || sc.Owner != sess.ID() {
				t.Fatalf("stored %+v", sc)
			}
			return
		}
	}
	t.Fatal("schedule not stored")
}

// senderChannel is the fake channel plus SenderOrigins: it owns its senders'
// questions, {fake, from=<x>} (as colleagues own {colleague, from=<x>}), never
// a reply (reply=true).
type senderChannel struct{ *fakeChannel }

func (senderChannel) OwnsOrigin(_ string, origin types.Origin) bool {
	return origin.Attr("from") != "" && origin.Attr("reply") == ""
}

// A channel that owns its senders' origins: a schedule created in a sender's
// turn records that origin and fires back to the channel — durably, also when
// that sender never spoke in this run and the conversation attribute is gone.
func TestSenderOriginsAreDurable(t *testing.T) {
	ch := senderChannel{newFakeChannel("fake")}
	a, model, _ := channelAgent(t, ch)
	sess, err := a.NewSession(t.TempDir(), model, SessionWithChannels(types.InputChannel{Type: "fake", Ref: "one"}))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	raiden := og("fake", "from", "raiden")
	if !sess.channels.listensTo(raiden) || sess.channels.listensTo(raiden.With("reply", "true")) {
		t.Fatal("OwnsOrigin is not consulted")
	}
	if sess.channels.listensTo(og("other", "from", "raiden")) {
		t.Fatal("a sender origin of ANOTHER kind must not be owned")
	}
	sess.emit(types.Event{Type: types.EventReceivedPrompt, Origin: raiden.Kind, OriginAttrs: raiden.Attrs})
	if got := sess.scheduleOrigin(); !got.Equal(raiden) {
		t.Errorf("scheduleOrigin = %v", got)
	}
	sess.emit(types.Event{Type: types.EventTurnEnd})
	before := len(ch.eventsOf("ONE"))
	a.fireScheduledPrompt(schedule.Schedule{Slug: "daily", Prompt: "status", Owner: sess.ID(), Origin: raiden})
	waitFor(t, "the fired turn reaches the channel", func() bool {
		evs := ch.eventsOf("ONE")[before:]
		return len(evs) > 0 && evs[len(evs)-1].Type == types.EventTurnEnd
	})
	if evs := ch.eventsOf("ONE")[before:]; evs[0].Origin != "fake" || evs[0].OriginAttrs["from"] != "raiden" {
		t.Errorf("fired with origin %v %v", evs[0].Origin, evs[0].OriginAttrs)
	}
}

// What a channel delivers is routed back to it — the session stamps the
// conversation that delivered it — and a channel cannot route a prompt to a
// conversation it was not given: a conversation attribute it sets is replaced,
// and so is a kind it sets.
func TestADeliveryIsStampedWithItsOwnConversation(t *testing.T) {
	ch := newFakeChannel("fake")
	a, model, _ := channelAgent(t, ch)
	sess, err := a.NewSession(t.TempDir(), model, SessionWithChannels(types.InputChannel{Type: "fake", Ref: "one"}))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	ch.mu.Lock()
	d := ch.listening["ONE"]
	ch.mu.Unlock()
	before := len(ch.eventsOf("ONE"))
	d(Inbound{Text: "from a sender", Origin: og("forged", "conversation", "ELSEWHERE", "user", "U1")})
	waitFor(t, "the turn reaches the channel", func() bool {
		evs := ch.eventsOf("ONE")[before:]
		return len(evs) > 0 && evs[len(evs)-1].Type == types.EventTurnEnd
	})
	e := ch.eventsOf("ONE")[before:][0]
	if e.Origin != "fake" || e.OriginAttrs["conversation"] != "ONE" || e.OriginAttrs["user"] != "U1" {
		t.Errorf("routed turn origin = %q %v, want kind fake, conversation ONE, user U1", e.Origin, e.OriginAttrs)
	}
}
