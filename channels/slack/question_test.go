package slack

import (
	"context"
	"testing"

	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/types"
)

// A question goes after the message, its answers numbered, in the same thread.
func TestAQuestionIsPostedWithItsAnswersNumbered(t *testing.T) {
	f := newFakeSlack(t)
	c := New(f.srv.URL, "xoxc-1", "xoxd-1")
	stop, _ := c.Listen(context.Background(), "C111", func(agent.Inbound) {})
	defer stop()
	f.waitConn()
	for _, e := range []types.Event{
		echo(types.EventReceivedPrompt, "C111", "100.1"),
		{Type: types.EventStreamTextDelta, Delta: "Both work."},
		{Type: types.EventToolCall, ToolName: types.AskTool, ToolArgs: `{"question":"Which?","options":["only one"]}`}, // refused: not a question
		{Type: types.EventToolCall, ToolName: types.AskTool, ToolArgs: `{"question":"Which **name**?","options":["GetUser","LoadUser"]}`},
		{Type: types.EventTurnEnd},
	} {
		c.HandleEvent("C111", e)
	}
	eventually(t, "the question", func() bool { p, _, _ := f.snapshot(); return len(p) == 2 })
	p, _, _ := f.snapshot()
	if p[0].text != "Both work." || p[1].text != "Which *name*?\n\n1. GetUser\n2. LoadUser" || p[1].thread != "100.1" {
		t.Errorf("posts = %+v", p)
	}
}
