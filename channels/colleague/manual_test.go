package colleague

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/configstore"
	"github.com/gurcuff91/harness/internal/config"
	"github.com/gurcuff91/harness/types"
)

// manualEnv is an isolated home, the scripted model and a run dir.
func manualEnv(t *testing.T) (run string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(config.SwapStoresForTest(configstore.NewInMemoryStore(), configstore.NewInMemoryStore()))
	model := newScriptedModel(t)
	if err := admin.RegisterOpenAI("scripted", model.srv.URL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider("scripted") })
	return shortDir(t)
}

func agentWith(t *testing.T, ch *Channel) *agent.Agent {
	t.Helper()
	a := agent.New(agent.AgentOptions{Store: store.NewInMemoryStore(), Channels: []agent.Channel{ch}})
	t.Cleanup(func() { a.Close() })
	return a
}

func toolNames(s *agent.Session) map[string]bool {
	m := map[string]bool{}
	for _, d := range s.Tools() {
		m[d.Name] = true
	}
	return m
}

func socketsIn(t *testing.T, dir string) []string {
	t.Helper()
	es, _ := os.ReadDir(dir)
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func colleagueEntries(s *agent.Session) int {
	n := 0
	for _, c := range s.Channels() {
		if c.Type == Type {
			n++
		}
	}
	return n
}

var colleagueIDs = func(s *agent.Session) []string {
	var out []string
	for _, c := range s.Channels() {
		if c.Type == Type {
			out = append(out, c.ID)
		}
	}
	return out
}

// A channel in manual mode (the default) is registered but joins nothing: a
// session that did not ask has no entry, no socket, no tools, no section, and
// is not in anyone's ColleagueList.
func TestManualChannelJoinsNoSessionByItself(t *testing.T) {
	run := manualEnv(t)
	a := agentWith(t, New(WithRunDir(run)))
	s, err := a.NewSession(t.TempDir(), "scripted/m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if colleagueEntries(s) != 0 {
		t.Errorf("channels = %v, want no colleague entry", s.Channels())
	}
	if got := socketsIn(t, run); len(got) != 0 {
		t.Errorf("sockets in the run dir: %v", got)
	}
	tn := toolNames(s)
	if tn["ColleagueList"] || tn["ColleagueAsk"] {
		t.Errorf("a session that did not join has colleague tools: %v", tn)
	}
	if strings.Contains(s.SystemPrompt(), "## Colleagues") {
		t.Error("a session that did not join has the Colleagues section")
	}
	if n := len(agent.LiveChannelClaims(Type)); n != 0 {
		t.Errorf("%d live colleague claims, want 0 (it would show in others' ColleagueList)", n)
	}
}

// Asking for it joins that session: fresh name, tools, section, socket, listed.
// Resuming again WITHOUT asking un-joins it: channels are never persisted.
func TestManualChannelJoinsWhenAskedAndLeavesWhenNotAsked(t *testing.T) {
	run := manualEnv(t)
	a := agentWith(t, New(WithRunDir(run)))
	first, err := a.NewSession(t.TempDir(), "scripted/m")
	if err != nil {
		t.Fatal(err)
	}
	id := first.ID()
	cwd := first.CWD()
	first.Close()

	joined, err := a.ResumeSession(id, agent.SessionWithChannels(types.InputChannel{Type: Type, Ref: "*"}))
	if err != nil {
		t.Fatal(err)
	}
	ids := colleagueIDs(joined)
	if len(ids) != 1 {
		t.Fatalf("joined channels = %v", joined.Channels())
	}
	tn := toolNames(joined)
	if !tn["ColleagueList"] || !tn["ColleagueAsk"] {
		t.Errorf("tools = %v", tn)
	}
	if !strings.Contains(joined.SystemPrompt(), "## Colleagues") {
		t.Error("the section is missing once joined")
	}
	if len(socketsIn(t, run)) != 1 {
		t.Errorf("sockets = %v, want exactly one", socketsIn(t, run))
	}
	live := agent.LiveChannelClaims(Type)
	if len(live) != 1 || live[0].ID != ids[0] {
		t.Errorf("live claims = %v", live)
	}
	_ = cwd
	joined.Close()

	again, err := a.ResumeSession(id)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if colleagueEntries(again) != 0 || toolNames(again)["ColleagueAsk"] || strings.Contains(again.SystemPrompt(), "## Colleagues") {
		t.Errorf("a resume without the option stayed a colleague: %v", again.Channels())
	}
	if len(socketsIn(t, run)) != 0 {
		t.Errorf("a socket was left behind: %v", socketsIn(t, run))
	}
}

// A concrete ref is the session's name, exactly; a second live session asking
// for it fails with the usual ErrChannelTaken (no new error).
func TestManualChannelKeepsAConcreteIdAndRefusesATakenOne(t *testing.T) {
	run := manualEnv(t)
	a := agentWith(t, New(WithRunDir(run)))
	want := types.InputChannel{Type: Type, Ref: "mileena-chaos"}
	s1, err := a.NewSession(t.TempDir(), "scripted/m", agent.SessionWithChannels(want))
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	if got := colleagueIDs(s1); len(got) != 1 || got[0] != "mileena-chaos" {
		t.Fatalf("name = %v, want exactly mileena-chaos", got)
	}
	_, err = a.NewSession(t.TempDir(), "scripted/m", agent.SessionWithChannels(want))
	if !errors.Is(err, agent.ErrChannelTaken) {
		t.Errorf("a taken id: %v, want ErrChannelTaken", err)
	}
	if len(socketsIn(t, run)) != 1 {
		t.Errorf("a failed open left a socket: %v", socketsIn(t, run))
	}
	// once the first leaves, the name is free again (the integration returns it on reopen)
	s1.Close()
	s3, err := a.NewSession(t.TempDir(), "scripted/m", agent.SessionWithChannels(want))
	if err != nil {
		t.Fatalf("the name was not released: %v", err)
	}
	defer s3.Close()
}

// A manual session that joined is a real colleague: another one finds it in its
// ColleagueList, asks it, and gets the answer.
func TestManualSessionThatJoinedAnswersAColleagueAsk(t *testing.T) {
	run := manualEnv(t)
	a := agentWith(t, New(WithRunDir(run)))
	join := agent.SessionWithChannels(types.InputChannel{Type: Type, Ref: "*"})
	asker, err := a.NewSession(t.TempDir(), "scripted/m", join)
	if err != nil {
		t.Fatal(err)
	}
	defer asker.Close()
	answerer, err := a.NewSession(t.TempDir(), "scripted/m", join)
	if err != nil {
		t.Fatal(err)
	}
	defer answerer.Close()
	al := &eventLog{}
	asker.Subscribe(al.add)
	bl := &eventLog{}
	answerer.Subscribe(bl.add)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	to := colleagueIDs(answerer)[0]
	if _, err := asker.PromptAndWait(ctx, "ASK "+to+": what is your module path?"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the asker gets the reply", func() bool {
		for _, p := range al.prompts() {
			if strings.HasPrefix(p.Origin, "colleague:"+to) && strings.HasSuffix(p.Origin, "#reply") {
				return true
			}
		}
		return false
	})
}

// Default behavior is unchanged where it was asked for: WithAutoJoin joins every
// session by itself (new, resumed, forked), each with its own name.
func TestAutoJoinStillJoinsEverySession(t *testing.T) {
	run := manualEnv(t)
	a := agentWith(t, New(WithRunDir(run), WithAutoJoin()))
	s1, err := a.NewSession(t.TempDir(), "scripted/m")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := a.NewSession(t.TempDir(), "scripted/m")
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	defer s2.Close()
	i1, i2 := colleagueIDs(s1), colleagueIDs(s2)
	if len(i1) != 1 || len(i2) != 1 || i1[0] == i2[0] {
		t.Fatalf("ids = %v / %v, want one distinct each", i1, i2)
	}
	if !toolNames(s1)["ColleagueAsk"] || !strings.Contains(s1.SystemPrompt(), "## Colleagues") {
		t.Error("auto-joined session lacks the tools or the section")
	}
	// resume joins by itself too
	id := s1.ID()
	s1.Close()
	r, err := a.ResumeSession(id)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if colleagueEntries(r) != 1 {
		t.Errorf("a resumed session did not auto-join: %v", r.Channels())
	}
}

// Two agents in one process, one automatic and one manual, do not affect each other.
func TestAnAutomaticAndAManualAgentDoNotAffectEachOther(t *testing.T) {
	run := manualEnv(t)
	auto := agentWith(t, New(WithRunDir(run), WithAutoJoin()))
	manual := agentWith(t, New(WithRunDir(run)))
	sa, err := auto.NewSession(t.TempDir(), "scripted/m")
	if err != nil {
		t.Fatal(err)
	}
	defer sa.Close()
	sm, err := manual.NewSession(t.TempDir(), "scripted/m")
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close()
	if colleagueEntries(sa) != 1 {
		t.Errorf("the automatic agent's session: %v", sa.Channels())
	}
	if colleagueEntries(sm) != 0 || toolNames(sm)["ColleagueAsk"] {
		t.Errorf("the manual agent's session joined: %v", sm.Channels())
	}
}

func TestAutoRefFollowsTheOption(t *testing.T) {
	if got := New().AutoRef(); got != "" {
		t.Errorf("default AutoRef = %q, want empty (manual)", got)
	}
	if got := New(WithAutoJoin()).AutoRef(); got != "*" {
		t.Errorf("WithAutoJoin AutoRef = %q, want *", got)
	}
}
