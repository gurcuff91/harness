//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gurcuff91/harness/agent/resources"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/agent/tools"
	"github.com/gurcuff91/harness/internal/providers"
	"github.com/gurcuff91/harness/types"
)

// taskProvider scripts a session that launches background commands. A prompt
// "bg <command>" calls Bash with background:true; any tool result is answered
// "launched"; a "<task …>" notice is recorded and answered "noted".
type taskProvider struct {
	fakeThinkingProbeProvider
	mu      sync.Mutex
	notices []string
	results []string
}

func (p *taskProvider) CompleteStream(ctx context.Context, req *types.Request, cb types.StreamCallback) (*types.Response, error) {
	text := func(s string) (*types.Response, error) {
		cb(types.StreamEvent{Type: types.StreamTextDelta, Delta: s})
		cb(types.StreamEvent{Type: types.StreamDone})
		return &types.Response{Text: s, Message: types.NewAssistantToolCallMessage(s, "", "", nil)}, nil
	}
	last := req.Messages[len(req.Messages)-1]
	for _, part := range last.Parts {
		if part.ToolResult != nil {
			p.mu.Lock()
			p.results = append(p.results, part.ToolResult.Output)
			p.mu.Unlock()
			return text("launched")
		}
	}
	txt := lastText(req)
	switch {
	case strings.HasPrefix(txt, "<task"):
		p.mu.Lock()
		p.notices = append(p.notices, txt)
		p.mu.Unlock()
		return text("noted")
	case strings.HasPrefix(txt, "bg "):
		args, _ := json.Marshal(map[string]any{"command": strings.TrimPrefix(txt, "bg "), "background": true})
		cb(types.StreamEvent{Type: types.StreamToolStart, ToolID: "c1", ToolName: "Bash"})
		cb(types.StreamEvent{Type: types.StreamToolEnd, ToolID: "c1", ToolName: "Bash", ToolArgs: args})
		cb(types.StreamEvent{Type: types.StreamDone})
		calls := []types.ToolCall{{ID: "c1", Name: "Bash", Input: args}}
		return &types.Response{Message: types.NewAssistantToolCallMessage("", "", "", calls), ToolCalls: calls}, nil
	}
	return text("ok")
}

func (p *taskProvider) gotNotices() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.notices...)
}
func (p *taskProvider) gotResults() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.results...)
}

func newTaskSession(t *testing.T) (*Session, *taskProvider, *eventLogT) {
	t.Helper()
	withCleanProviderRegistry(t)
	var thinking string
	name := "task-" + strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	p := &taskProvider{fakeThinkingProbeProvider: fakeThinkingProbeProvider{name: name, lastThinking: &thinking}}
	providers.AddForTest(p)
	a := New(AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil()})
	t.Cleanup(func() { a.Close() })
	sess, err := a.NewSession(t.TempDir(), name+"/fake-model")
	if err != nil {
		t.Fatal(err)
	}
	l := &eventLogT{}
	sess.Subscribe(l.add)
	return sess, p, l
}

type eventLogT struct {
	mu sync.Mutex
	ev []types.Event
}

func (l *eventLogT) add(e types.Event) { l.mu.Lock(); l.ev = append(l.ev, e); l.mu.Unlock() }
func (l *eventLogT) of(t types.EventType) []types.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []types.Event
	for _, e := range l.ev {
		if e.Type == t {
			out = append(out, e)
		}
	}
	return out
}

// sleepBase makes the sleep durations this run uses unique to it: a process left
// behind by another run (a killed test, a mutant) with the same command line
// must never be mistaken for this test's children.
var sleepBase = 20000 + os.Getpid()%9000*3

func sleepTag(i int) string { return strconv.Itoa(sleepBase + i) }

func alive(tag string) bool {
	out, _ := exec.Command("pgrep", "-f", "-x", tag).Output() // the whole command line, not a substring
	return strings.TrimSpace(string(out)) != ""
}

// Bash with background launches a TASK: it returns at once with its name, pid
// and log; the session lists it as live and announces task_start.
func TestBackgroundBashLaunchesANamedTask(t *testing.T) {
	sess, p, l := newTaskSession(t)
	if _, err := sess.PromptAndWait(context.Background(), "bg sleep 30"); err != nil {
		t.Fatal(err)
	}
	res := p.gotResults()
	if len(res) != 1 || !strings.Contains(res[0], "Started task ") || !strings.Contains(res[0], "PID") || !strings.Contains(res[0], "Log: ") {
		t.Fatalf("result = %q", res)
	}
	tasks := sess.Tasks()
	if len(tasks) != 1 || tasks[0].Name == "" || tasks[0].PID == 0 || !strings.HasSuffix(tasks[0].Log, ".log") {
		t.Fatalf("Tasks() = %+v", tasks)
	}
	if !strings.Contains(res[0], tasks[0].Name) {
		t.Errorf("the result does not name the task %q: %q", tasks[0].Name, res[0])
	}
	if st := l.of(types.EventTaskStart); len(st) != 1 || st[0].Task != tasks[0].Name || st[0].TaskPID != tasks[0].PID || st[0].TaskLog != tasks[0].Log {
		t.Errorf("task_start = %+v", st)
	}
	if d := sess.Detail(); len(d.Tasks) != 1 || d.Tasks[0].Name != tasks[0].Name {
		t.Errorf("Detail().Tasks = %+v", d.Tasks)
	}
	sess.Close()
}

// A task that ends BY ITSELF tells the model once, with a prompt: its name, its
// exit code and the log. The prompt is shown to people as one line.
func TestATaskThatEndsNotifiesTheModelOnce(t *testing.T) {
	sess, p, l := newTaskSession(t)
	if _, err := sess.PromptAndWait(context.Background(), "bg echo hello; exit 3"); err != nil {
		t.Fatal(err)
	}
	name := ""
	waitFor(t, "the notice to reach the model", func() bool { return len(p.gotNotices()) == 1 })
	n := p.gotNotices()[0]
	for _, ts := range sess.Tasks() {
		name = ts.Name
	}
	stop := l.of(types.EventTaskStop)
	if len(stop) != 1 || stop[0].TaskResult != types.TaskExited || stop[0].TaskExit != 3 || stop[0].TaskLog == "" {
		t.Fatalf("task_stop = %+v", stop)
	}
	name = stop[0].Task
	for _, want := range []string{`<task name="` + name + `"`, `exit="3"`, stop[0].TaskLog, `</task>`} {
		if !strings.Contains(n, want) {
			t.Errorf("the notice lacks %q:\n%s", want, n)
		}
	}
	if len(sess.Tasks()) != 0 {
		t.Errorf("the ended task is still live: %+v", sess.Tasks())
	}
	// the person sees one line, and it says it failed
	var shown string
	for _, m := range sess.AllMessages() {
		if m.Role == types.RoleUser && m.Meta != nil && strings.HasPrefix(m.Meta.Origin, "task:") {
			shown = m.Meta.Display
			if m.Meta.Origin != "task:"+name {
				t.Errorf("origin = %q", m.Meta.Origin)
			}
		}
	}
	if !strings.HasPrefix(shown, "task:"+name+" exit 3") {
		t.Errorf("display = %q", shown)
	}
	time.Sleep(200 * time.Millisecond)
	if got := len(p.gotNotices()); got != 1 {
		t.Errorf("%d notices, want exactly one", got)
	}
	sess.Close()
}

// exit 0 is a notice too, and says so: the model is waiting to know.
func TestATaskThatSucceedsSaysExitZero(t *testing.T) {
	sess, p, _ := newTaskSession(t)
	sess.PromptAndWait(context.Background(), "bg true")
	waitFor(t, "the notice", func() bool { return len(p.gotNotices()) == 1 })
	if n := p.gotNotices()[0]; !strings.Contains(n, `exit="0"`) {
		t.Errorf("notice = %s", n)
	}
	sess.Close()
}

// A task ended by a SIGNAL (the model's own `kill`) sends NO prompt — the model
// knows it did it, and a prompt costs a turn — but the frontends hear
// task_stop (result killed), the tree is gone, and the list is empty.
func TestAKilledTaskSendsNoPromptButTheEvent(t *testing.T) {
	sess, p, l := newTaskSession(t)
	sess.PromptAndWait(context.Background(), "bg sleep "+sleepTag(0)+" & sleep "+sleepTag(1)+"; wait")
	task := sess.Tasks()[0]
	time.Sleep(400 * time.Millisecond)
	if !alive("sleep " + sleepTag(0)) {
		t.Fatal("the task's children never started")
	}
	if err := exec.Command("kill", strconv.Itoa(task.PID)).Run(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "task_stop", func() bool { return len(l.of(types.EventTaskStop)) == 1 })
	stop := l.of(types.EventTaskStop)[0]
	if stop.TaskResult != types.TaskKilled || stop.Task != task.Name {
		t.Errorf("task_stop = %+v", stop)
	}
	time.Sleep(500 * time.Millisecond)
	if alive("sleep "+sleepTag(0)) || alive("sleep "+sleepTag(1)) {
		t.Error("a child of the killed task is still running")
	}
	if n := p.gotNotices(); len(n) != 0 {
		t.Errorf("a killed task sent the model a prompt: %v", n)
	}
	if len(sess.Tasks()) != 0 {
		t.Errorf("tasks = %+v", sess.Tasks())
	}
	sess.Close()
}

// Stop (the turn) leaves tasks alone, like sub-agents; Close takes them down
// with their whole tree, tells the frontends (cancelled) and sends no prompt.
func TestStopKeepsTasksAndCloseKillsThem(t *testing.T) {
	sess, p, l := newTaskSession(t)
	sess.PromptAndWait(context.Background(), "bg sleep "+sleepTag(2)+" & sleep "+sleepTag(3)+"; wait")
	time.Sleep(400 * time.Millisecond)
	sess.Stop()
	time.Sleep(300 * time.Millisecond)
	if len(sess.Tasks()) != 1 || !alive("sleep "+sleepTag(2)) {
		t.Fatalf("Stop() touched the task: %+v", sess.Tasks())
	}
	sess.Close()
	if len(sess.Tasks()) != 0 {
		t.Errorf("Close left tasks listed: %+v", sess.Tasks())
	}
	stop := l.of(types.EventTaskStop)
	if len(stop) != 1 || stop[0].TaskResult != types.TaskCancelled {
		t.Errorf("task_stop = %+v, want one, cancelled", stop)
	}
	time.Sleep(400 * time.Millisecond)
	if alive("sleep "+sleepTag(2)) || alive("sleep "+sleepTag(3)) {
		t.Error("Close left the task's processes running")
	}
	if n := p.gotNotices(); len(n) != 0 {
		t.Errorf("a cancelled task sent a prompt: %v", n)
	}
}

// Closing the AGENT (the TUI quitting) takes down the tasks of every session.
func TestClosingTheAgentKillsTheTasksOfItsSessions(t *testing.T) {
	withCleanProviderRegistry(t)
	var thinking string
	name := "task-agentclose"
	p := &taskProvider{fakeThinkingProbeProvider: fakeThinkingProbeProvider{name: name, lastThinking: &thinking}}
	providers.AddForTest(p)
	a := New(AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil()})
	sess, err := a.NewSession(t.TempDir(), name+"/fake-model")
	if err != nil {
		t.Fatal(err)
	}
	sess.PromptAndWait(context.Background(), "bg sleep "+sleepTag(4)+" & sleep "+sleepTag(5)+"; wait")
	time.Sleep(400 * time.Millisecond)
	if !alive("sleep " + sleepTag(4)) {
		t.Fatal("the task never started")
	}
	a.Close()
	time.Sleep(500 * time.Millisecond)
	if alive("sleep "+sleepTag(4)) || alive("sleep "+sleepTag(5)) {
		t.Error("closing the agent left a task running")
		exec.Command("pkill", "-9", "-f", "sleep "+sleepTag(4)).Run()
	}
}

// At most 20 tasks live at once per session; the 21st is refused with a message
// the model can act on, and nothing is started.
func TestTheTwentyFirstTaskIsRefused(t *testing.T) {
	sess, _, _ := newTaskSession(t)
	defer sess.Close()
	for i := 0; i < maxLiveTasks; i++ {
		if _, err := sess.launchTask("sleep 60"); err != nil {
			t.Fatalf("task %d: %v", i+1, err)
		}
	}
	_, err := sess.launchTask("sleep 60")
	if err == nil || !strings.Contains(err.Error(), "20") {
		t.Fatalf("the 21st task: %v, want a refusal naming the limit", err)
	}
	if n := len(sess.Tasks()); n != maxLiveTasks {
		t.Errorf("%d live tasks, want %d", n, maxLiveTasks)
	}
}

// Names are unique among the live tasks, and Tasks() is in launch order.
func TestTaskNamesAreUniqueAndInLaunchOrder(t *testing.T) {
	sess, _, _ := newTaskSession(t)
	defer sess.Close()
	var launched []string
	for i := 0; i < 8; i++ {
		n, err := sess.launchTask("sleep 60")
		if err != nil {
			t.Fatal(err)
		}
		launched = append(launched, n.Name)
	}
	seen := map[string]bool{}
	for i, ts := range sess.Tasks() {
		if seen[ts.Name] {
			t.Errorf("duplicate name %q", ts.Name)
		}
		seen[ts.Name] = true
		if ts.Name != launched[i] {
			t.Errorf("position %d is %q, launched %q", i, ts.Name, launched[i])
		}
	}
}

// What a task prints cannot leave its notice's envelope: the notice holds the
// name, code and log path — never the task's output — and the name and path are
// attributes, escaped.
func TestATaskNoticeCannotBeForged(t *testing.T) {
	got := taskNotice("x\"><task name=\"y", 0, "/tmp/a\"</task>.log")
	if strings.Count(got, "<task") != 1 || strings.Count(got, "</task") != 1 {
		t.Errorf("the notice was opened or closed from inside:\n%s", got)
	}
	_ = os.Getenv
}

// SessionInfo — the tool the section sends the model to when it waits on a task
// nothing told it about — lists the live tasks with the PID to kill and the log
// to read; an idle session reports an empty ARRAY.
func TestSessionInfoToolListsTheLiveTasks(t *testing.T) {
	sess, _, _ := newTaskSession(t)
	defer sess.Close()
	call := func() map[string]any {
		out, _, err := sess.toolsVal.Load().(*tools.Registry).Run(context.Background(), "SessionInfo", json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if tasks, ok := call()["tasks"].([]any); !ok || len(tasks) != 0 {
		t.Fatalf("an idle session must report \"tasks\":[]: %v", call()["tasks"])
	}
	task, err := sess.launchTask("sleep " + sleepTag(9))
	if err != nil {
		t.Fatal(err)
	}
	tasks, _ := call()["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("tasks = %v", tasks)
	}
	got := tasks[0].(map[string]any)
	if got["name"] != task.Name || int(got["pid"].(float64)) != task.PID || got["log"] != task.Log {
		t.Errorf("task = %v, want %+v", got, task)
	}
}
