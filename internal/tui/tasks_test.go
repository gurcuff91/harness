package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/gurcuff91/harness/client"
)

func taskNamesOf(tu *TUI) []string { return tu.view().taskNames }

// The status line says which tasks run: after the sub-agents, before the channels.
func TestStatusLineHasTasksBetweenSubagentsAndChannels(t *testing.T) {
	chs := []client.ChannelInfo{{Type: "slack", ID: "C1", Name: "#x"}}
	full, short := statusLineTextsWithTasks([]string{"a"}, []string{"gnarly-build", "dev-server"}, chs)
	if full != "subagents [a]  tasks [gnarly-build, dev-server]  channels [slack: #x]" {
		t.Errorf("full = %q", full)
	}
	if short != "subagents [1]  tasks [2]  channels [slack: 1]" {
		t.Errorf("short = %q", short)
	}
	if f, _ := statusLineTextsWithTasks(nil, []string{"x"}, nil); f != "tasks [x]" {
		t.Errorf("only tasks = %q", f)
	}
	if f, s := statusLineTextsWithTasks(nil, nil, nil); f != "" || s != "" {
		t.Errorf("nothing = %q %q", f, s)
	}
	// the old function is the same without tasks
	if f, _ := statusLineTexts([]string{"a"}, chs); f != "subagents [a]  channels [slack: #x]" {
		t.Errorf("statusLineTexts changed: %q", f)
	}
}

func TestTaskEventsAddRemoveNoDuplicates(t *testing.T) {
	tu := newTestTUIForEvents()
	ctx := context.Background()
	start := func(n string) { tu.applyTaskEvent(ctx, client.Event{Type: "task_start", Name: n}) }
	stop := func(n string) { tu.applyTaskEvent(ctx, client.Event{Type: "task_stop", Name: n, Result: "exited"}) }
	start("a")
	start("b")
	start("a")
	if got := strings.Join(taskNamesOf(tu), ","); got != "a,b" {
		t.Fatalf("duplicates: %s", got)
	}
	stop("zzz")
	stop("a")
	if got := strings.Join(taskNamesOf(tu), ","); got != "b" {
		t.Fatalf("after stop: %s", got)
	}
	stop("b")
	if len(taskNamesOf(tu)) != 0 {
		t.Fatalf("not empty: %v", taskNamesOf(tu))
	}
}

// Through the real consumer: the SSE events reach the list — and do not touch
// the sub-agents' list.
func TestConsumeEventsAppliesTaskEvents(t *testing.T) {
	tu := newTestTUIForEvents()
	ch := make(chan client.Event, 5)
	ch <- client.Event{Type: "task_start", Name: "a"}
	ch <- client.Event{Type: "task_start", Name: "b"}
	ch <- client.Event{Type: "subagent_start", Name: "s"}
	ch <- client.Event{Type: "task_stop", Name: "a", Result: "killed"}
	close(ch)
	tu.consumeEvents(context.Background(), ch)
	if got := strings.Join(taskNamesOf(tu), ","); got != "b" {
		t.Fatalf("tasks = %s", got)
	}
	if got := strings.Join(names(tu), ","); got != "s" {
		t.Fatalf("subagents = %s (a task event touched them)", got)
	}
}

// A session switch starts from the new session's own live tasks.
func TestSwitchResetsAndInitializesTasksFromTheDetail(t *testing.T) {
	tu := newTestTUIForEvents()
	tu.setTasks([]client.Task{{Name: "x"}, {Name: "y"}})
	if got := strings.Join(taskNamesOf(tu), ","); got != "x,y" {
		t.Fatalf("initial from detail: %s", got)
	}
	tu.setTasks(nil)
	if len(taskNamesOf(tu)) != 0 {
		t.Fatalf("must reset: %v", taskNamesOf(tu))
	}
}

// An event of a stream that was replaced must not touch the new session.
func TestStaleStreamTaskEventsAreIgnored(t *testing.T) {
	tu := newTestTUIForEvents()
	tu.setTasks([]client.Task{{Name: "keep"}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tu.applyTaskEvent(ctx, client.Event{Type: "task_start", Name: "ghost"})
	tu.applyTaskEvent(ctx, client.Event{Type: "task_stop", Name: "keep"})
	if got := strings.Join(taskNamesOf(tu), ","); got != "keep" {
		t.Fatalf("tasks = %s", got)
	}
}
