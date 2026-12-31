package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gurcuff91/harness/agent/resources"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/agent/tools"
	"github.com/gurcuff91/harness/internal/providers"
	"github.com/gurcuff91/harness/types"
)

// askStep is one model answer: a text and the tool calls that follow it.
type askStep struct {
	text  string
	calls []types.ToolCall
}

// askProvider answers each request with the next step ("done" after the last)
// and records the requests.
type askProvider struct {
	fakeThinkingProbeProvider
	mu    sync.Mutex
	steps []askStep
	reqs  []*types.Request
}

func (p *askProvider) CompleteStream(_ context.Context, req *types.Request, cb types.StreamCallback) (*types.Response, error) {
	p.mu.Lock()
	step := askStep{text: "done"}
	if n := len(p.reqs); n < len(p.steps) {
		step = p.steps[n]
	}
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	if step.text != "" {
		cb(types.StreamEvent{Type: types.StreamTextDelta, Delta: step.text})
	}
	for _, c := range step.calls {
		cb(types.StreamEvent{Type: types.StreamToolStart, ToolID: c.ID, ToolName: c.Name})
		cb(types.StreamEvent{Type: types.StreamToolEnd, ToolID: c.ID, ToolName: c.Name, ToolArgs: c.Input})
	}
	cb(types.StreamEvent{Type: types.StreamDone})
	return &types.Response{Text: step.text, ToolCalls: step.calls, Message: types.NewAssistantToolCallMessage(step.text, "", "", step.calls)}, nil
}

const askArgs = `{"question":"Which name?","options":["GetUser","LoadUser"]}`

func call(id, name, args string) types.ToolCall {
	return types.ToolCall{ID: id, Name: name, Input: json.RawMessage(args)}
}

type askRun struct {
	sess   *Session
	p      *askProvider
	text   string
	err    error
	events []types.Event
}

func runAsk(t *testing.T, opts AgentOptions, steps ...askStep) *askRun {
	t.Helper()
	withCleanProviderRegistry(t)
	var thinking string
	p := &askProvider{steps: steps}
	p.fakeThinkingProbeProvider = fakeThinkingProbeProvider{name: "ask-fake", lastThinking: &thinking}
	providers.AddForTest(p)
	opts.Store, opts.ResourceLoader = store.NewInMemoryStore(), resources.Nil()
	a := New(opts)
	t.Cleanup(func() { a.Close() })
	sess, err := a.NewSession(t.TempDir(), "ask-fake/fake-model")
	if err != nil {
		t.Fatal(err)
	}
	r := &askRun{sess: sess, p: p}
	var mu sync.Mutex
	sess.Subscribe(func(e types.Event) { mu.Lock(); r.events = append(r.events, e); mu.Unlock() })
	r.text, r.err = sess.PromptAndWait(context.Background(), "rename it")
	mu.Lock()
	defer mu.Unlock()
	r.events = append([]types.Event(nil), r.events...)
	return r
}

// everyCallHasItsResult: an orphan call breaks the next request.
func everyCallHasItsResult(t *testing.T, s *Session) {
	t.Helper()
	calls, results := map[string]bool{}, map[string]bool{}
	for _, m := range s.AllMessages() {
		for _, p := range m.Parts {
			if p.ToolCall != nil {
				calls[p.ToolCall.ID] = true
			}
			if p.ToolResult != nil {
				results[p.ToolResult.ID] = true
			}
		}
	}
	for id := range calls {
		if !results[id] {
			t.Errorf("call %s has no result in the history", id)
		}
	}
}

func TestAskEndsTheTurnAndTheAnswerIsANormalPrompt(t *testing.T) {
	r := runAsk(t, AgentOptions{EnableAsk: true}, askStep{"Both work.", []types.ToolCall{call("a1", "Ask", askArgs)}}, askStep{text: "renamed"})
	if r.err != nil {
		t.Fatal(r.err)
	}
	if len(r.p.reqs) != 1 {
		t.Fatalf("%d model calls, want 1: Ask ends the turn", len(r.p.reqs))
	}
	if want := "Both work.\n\nWhich name?\n\n1. GetUser\n2. LoadUser"; r.text != want {
		t.Errorf("text = %q, want %q", r.text, want)
	}
	if n, m := countType(r.events, types.EventLoopStart), countType(r.events, types.EventLoopEnd); n != 1 || m != 1 {
		t.Errorf("loop_start = %d, loop_end = %d", n, m)
	}
	if countType(r.events, types.EventTurnEnd) != 1 || countType(r.events, types.EventError) != 0 {
		t.Error("the turn must end once, without an error")
	}
	var seen bool
	for _, e := range r.events {
		if e.Type == types.EventToolCall && e.ToolName == types.AskTool {
			q, err := types.ParseQuestion([]byte(e.ToolArgs))
			seen = err == nil && q.Question == "Which name?"
		}
	}
	if !seen {
		t.Error("the frontends read the question from tool_call: none was emitted")
	}
	everyCallHasItsResult(t, r.sess)
	if text, err := r.sess.PromptAndWait(context.Background(), "GetUser"); err != nil || text != "renamed" {
		t.Errorf("answer turn = %q, %v", text, err)
	}
}

func TestAnInvalidAskDoesNotEndTheTurn(t *testing.T) {
	r := runAsk(t, AgentOptions{EnableAsk: true},
		askStep{"", []types.ToolCall{call("a1", "Ask", `{"question":"Which?","options":["only one"]}`)}},
		askStep{"", []types.ToolCall{call("a2", "Ask", askArgs)}})
	if len(r.p.reqs) != 2 {
		t.Fatalf("%d model calls, want 2: the model corrects a refused call", len(r.p.reqs))
	}
	if r.text != "Which name?\n\n1. GetUser\n2. LoadUser" {
		t.Errorf("text = %q", r.text)
	}
	everyCallHasItsResult(t, r.sess)
}

func TestAskBesideAnotherToolKeepsBothResults(t *testing.T) {
	r := runAsk(t, AgentOptions{EnableAsk: true}, askStep{"x", []types.ToolCall{call("i1", "SessionInfo", `{}`), call("a1", "Ask", askArgs)}})
	if len(r.p.reqs) != 1 {
		t.Fatalf("%d model calls, want 1", len(r.p.reqs))
	}
	everyCallHasItsResult(t, r.sess)
}

// An embedder's own tool named Ask, without EnableAsk, is just a tool.
func TestACustomToolNamedAskDoesNotEndTheTurn(t *testing.T) {
	own := tools.Tool{Def: types.ToolDef{Name: "Ask", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Execute: func(context.Context, json.RawMessage) (string, error) { return "GetUser", nil }}
	r := runAsk(t, AgentOptions{Tools: []tools.Tool{own}}, askStep{"", []types.ToolCall{call("a1", "Ask", askArgs)}})
	if len(r.p.reqs) != 2 || r.text != "done" {
		t.Errorf("%d model calls, text %q: the turn must go on", len(r.p.reqs), r.text)
	}
}

func TestAskIsOptIn(t *testing.T) {
	for name, tc := range map[string]struct {
		opts AgentOptions
		want bool
	}{
		"off":        {AgentOptions{}, false},
		"on":         {AgentOptions{EnableAsk: true}, true},
		"disallowed": {AgentOptions{EnableAsk: true, DisallowedTools: []string{tools.ToolAsk}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := runAsk(t, tc.opts)
			if got := toolNames(r.sess)["Ask"]; got != tc.want {
				t.Errorf("tool = %v", got)
			}
			if got := strings.Contains(r.p.reqs[0].SystemPrompt, "## Asking the person"); got != tc.want {
				t.Errorf("section = %v", got)
			}
		})
	}
}

// At the iteration limit the summary request offers Ask and nothing else.
func TestAtTheIterationLimitTheModelAsksHowToGoOn(t *testing.T) {
	loop := askStep{"", []types.ToolCall{call("i1", "SessionInfo", `{}`)}}
	for name, tc := range map[string]struct {
		last askStep
		want string
	}{
		"summary and question":  {askStep{"Half done.", []types.ToolCall{call("a1", "Ask", askArgs)}}, "Half done.\n\nWhich name?\n\n1. GetUser\n2. LoadUser"},
		"question alone":        {askStep{"", []types.ToolCall{call("a1", "Ask", askArgs)}}, "Which name?\n\n1. GetUser\n2. LoadUser"},
		"summary alone":         {askStep{text: "Half done."}, "Half done."},
		"summary, refused call": {askStep{"Half done.", []types.ToolCall{call("a1", "Ask", `{}`)}}, "Half done."},
	} {
		t.Run(name, func(t *testing.T) {
			r := runAsk(t, AgentOptions{EnableAsk: true, MaxIterations: 2}, loop, tc.last)
			if r.err != nil || r.text != tc.want {
				t.Fatalf("text = %q, %v; want %q", r.text, r.err, tc.want)
			}
			last := r.p.reqs[len(r.p.reqs)-1]
			if len(last.Tools) != 1 || last.Tools[0].Name != "Ask" {
				t.Errorf("tools of the summary request = %+v", last.Tools)
			}
			if b, _ := json.Marshal(last.Messages); !strings.Contains(string(b), "calling Ask") {
				t.Error("the summary request does not ask for the question")
			}
			everyCallHasItsResult(t, r.sess)
		})
	}
}

// A model with a history full of tool calls may make one more at the limit: a
// tool that request did not offer never runs, and the model is told and answers.
func TestAtTheIterationLimitNoOtherToolRuns(t *testing.T) {
	loop := askStep{"", []types.ToolCall{call("i1", "SessionInfo", `{}`)}}
	for name, tc := range map[string]struct {
		ask   bool
		steps []askStep
		want  string
		fails bool
	}{
		"then it asks":        {true, []askStep{{"", []types.ToolCall{call("b1", "Write", `{"path":"x.txt","content":"x"}`)}}, {"Half done.", []types.ToolCall{call("a1", "Ask", askArgs)}}}, "Half done.\n\nWhich name?\n\n1. GetUser\n2. LoadUser", false},
		"without Ask, too":    {false, []askStep{{"", []types.ToolCall{call("b1", "Write", `{"path":"x.txt","content":"x"}`)}}, {text: "Half done."}}, "Half done.", false},
		"a refused Ask alone": {true, []askStep{{"", []types.ToolCall{call("a1", "Ask", `{}`)}}, {"", []types.ToolCall{call("a2", "Ask", askArgs)}}}, "Which name?\n\n1. GetUser\n2. LoadUser", false},
		"it never gives in": {true, []askStep{
			{"", []types.ToolCall{call("b1", "Write", `{"path":"x.txt","content":"x"}`)}}, {"", []types.ToolCall{call("b2", "Write", `{"path":"x.txt","content":"x"}`)}},
			{"", []types.ToolCall{call("b3", "Write", `{"path":"x.txt","content":"x"}`)}}, {text: "too late"}}, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			r := runAsk(t, AgentOptions{EnableAsk: tc.ask, MaxIterations: 2}, append([]askStep{loop}, tc.steps...)...)
			if _, err := os.Stat(filepath.Join(r.sess.CWD(), "x.txt")); err == nil {
				t.Fatal("the tool ran after the limit")
			}
			if (r.err != nil) != tc.fails || r.text != tc.want {
				t.Errorf("text = %q, %v; want %q", r.text, r.err, tc.want)
			}
			everyCallHasItsResult(t, r.sess)
		})
	}
}

func TestAtTheIterationLimitWithoutAskNothingChanges(t *testing.T) {
	r := runAsk(t, AgentOptions{MaxIterations: 2}, askStep{"", []types.ToolCall{call("i1", "SessionInfo", `{}`)}}, askStep{text: "Half done."})
	last := r.p.reqs[len(r.p.reqs)-1]
	b, _ := json.Marshal(last.Messages)
	if len(last.Tools) != 0 || strings.Contains(string(b), "calling Ask") || !strings.Contains(string(b), "ask the user if they want you to continue") {
		t.Errorf("the summary request changed: tools %v", last.Tools)
	}
}
