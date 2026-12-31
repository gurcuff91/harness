package colleague

import (
	"context"
	"testing"

	"github.com/gurcuff91/harness/types"
)

// A turn that ends with a question answers the colleague with its text AND the
// question, also when another tool is called beside it.
func TestAQuestionIsPartOfTheReply(t *testing.T) {
	ch := New(WithRunDir(shortDir(t)))
	var got, mine inboxRec
	stop, err := ch.Listen(context.Background(), "asker-one", got.deliver)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	stop2, err := ch.Listen(context.Background(), "raiden-god", mine.deliver)
	if err != nil {
		t.Fatal(err)
	}
	defer stop2()
	for _, e := range []types.Event{
		{Type: types.EventReceivedPrompt, Origin: Type, OriginAttrs: map[string]string{types.AttrConversation: "raiden-god", types.AttrFrom: "asker-one"}},
		{Type: types.EventStreamTextDelta, Delta: "LET ME CHECK"},
		{Type: types.EventToolCall, ToolName: "Bash", ToolArgs: `{}`},
		{Type: types.EventStreamTextDelta, Delta: "Both work."},
		{Type: types.EventToolCall, ToolName: types.AskTool, ToolArgs: `{"question":"Which name?","options":["GetUser","LoadUser"]}`},
		{Type: types.EventToolCall, ToolName: "SessionInfo", ToolArgs: `{}`},
		{Type: types.EventTurnEnd},
	} {
		ch.HandleEvent("raiden-god", e)
	}
	eventually(t, "the reply", func() bool { return len(got.all()) == 1 })
	if text, want := got.all()[0].Text, "Both work.\n\nWhich name?\n\n1. GetUser\n2. LoadUser"; text != want {
		t.Errorf("reply = %q, want %q", text, want)
	}
}
