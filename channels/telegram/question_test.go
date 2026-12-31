package telegram

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gurcuff91/harness/types"
)

// ask feeds the channel a turn, answering chat, that ends with a question.
func (f *fixture) ask(chat int64, options ...string) {
	args, _ := json.Marshal(types.Question{Question: "Which name?", Options: options})
	id := fmt.Sprint(botID)
	f.ch.HandleEvent(id, types.Event{Type: types.EventReceivedPrompt, Origin: Type,
		OriginAttrs: map[string]string{types.AttrConversation: id, types.AttrChat: fmt.Sprint(chat), types.AttrUser: "@gus_test"}})
	f.ch.HandleEvent(id, types.Event{Type: types.EventStreamTextDelta, Delta: "Both work."})
	f.ch.HandleEvent(id, types.Event{Type: types.EventToolCall, ToolName: types.AskTool, ToolArgs: string(args)})
	f.ch.HandleEvent(id, types.Event{Type: types.EventTurnEnd})
}

// press queues a press of button data on message msgID, as Telegram sends it.
func (f *fakeBotAPI) press(msgID int, user, data string, kb *InlineKeyboard) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.queue = append(f.queue, Update{UpdateID: f.nextID, CallbackQuery: &CallbackQuery{ID: fmt.Sprint("cb", f.nextID), From: &User{ID: 7, Username: user}, Data: data,
		Message: &Message{MessageID: msgID, Chat: Chat{ID: 555}, Text: "Which name?", Entities: json.RawMessage(`[{"type":"bold","offset":0,"length":5}]`), ReplyMarkup: kb}}})
}

func (f *fakeBotAPI) seen() (edits, callbacks []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.edits...), append([]map[string]any(nil), f.callbacks...)
}

func TestAQuestionHasOneButtonPerAnswer(t *testing.T) {
	f := newFixture(t, "gus_test")
	f.ask(555, "GetUser", "Mantén 30 días")
	eventually(t, "the question", func() bool { return len(f.api.sentTo(555)) == 2 })
	s := f.api.sentTo(555)
	if !strings.Contains(s[0].Text, "Both work") || s[0].Buttons != nil {
		t.Errorf("the message goes first and plain: %+v", s[0])
	}
	want := `{"inline_keyboard":[[{"text":"GetUser","callback_data":"ask:0"}],[{"text":"Mantén 30 días","callback_data":"ask:1"}]]}`
	if got, _ := json.Marshal(s[1].Buttons); string(got) != want {
		t.Errorf("buttons = %s", got)
	}
	if s[1].Text != "Which name?" {
		t.Errorf("text = %q: short answers are read on their buttons", s[1].Text)
	}
}

func TestLongAnswersAreAlsoListed(t *testing.T) {
	f := newFixture(t, "gus_test")
	long := "Continue from where you stopped, with the other nine files"
	f.ask(555, long, "Stop")
	eventually(t, "the question", func() bool { return len(f.api.sentTo(555)) == 2 })
	if s := f.api.sentTo(555)[1]; !strings.Contains(s.Text, long) || s.Buttons == nil || s.Buttons.Rows[0][0].Text != long {
		t.Errorf("a button is cut by the screen: the text must list the answers too: %+v", s)
	}
}

func TestAQuestionTelegramRefusesIsSentAsText(t *testing.T) {
	f := newFixture(t, "gus_test")
	f.api.rejectButtons = true
	f.ask(555, "GetUser", "LoadUser")
	eventually(t, "the question", func() bool { return len(f.api.sentTo(555)) == 2 })
	if s := f.api.sentTo(555)[1]; !strings.Contains(s.Text, "GetUser") || !strings.Contains(s.Text, "LoadUser") {
		t.Errorf("text = %q", s.Text)
	}
}

func TestAPressIsThePersonsMessage(t *testing.T) {
	f := newFixture(t, "gus_test")
	kb := &InlineKeyboard{Rows: [][]InlineButton{{{Text: "GetUser", Data: "ask:0"}}, {{Text: "LoadUser", Data: "ask:1"}}}}
	f.api.press(90, "Gus_Test", "ask:1", kb)
	f.api.press(90, "gus_test", "ask:0", kb) // a second press before the buttons go
	f.api.press(91, "gus_test", "ask:0", kb) // another question
	eventually(t, "both answers", func() bool { return len(f.log.prompts()) == 2 })
	eventually(t, "every press acknowledged", func() bool { _, cb := f.api.seen(); return len(cb) == 3 })
	time.Sleep(50 * time.Millisecond)
	p := f.log.prompts()
	if len(p) != 2 || p[0].Output != "LoadUser" || p[1].Output != "GetUser" {
		t.Fatalf("prompts = %+v", p)
	}
	want := types.Origin{Kind: Type}.With(types.AttrConversation, fmt.Sprint(botID)).With(types.AttrChat, "555").With(types.AttrUser, "@Gus_Test")
	if !p[0].PromptOrigin().Equal(want) {
		t.Errorf("origin = %v, want %v", p[0].PromptOrigin(), want)
	}
	edits, _ := f.api.seen()
	if len(edits) != 2 || edits[0]["text"] != "Which name?\n\n✅ LoadUser" || edits[0]["message_id"] != float64(90) || edits[0]["entities"] == nil {
		t.Errorf("edits = %+v", edits)
	}
	if _, has := edits[0]["reply_markup"]; has {
		t.Error("the buttons must go")
	}
	eventually(t, "the reply in the chat", func() bool { return len(f.api.sentTo(555)) > 0 })
}

func TestAPressThatIsNotAnAnswerReachesNobody(t *testing.T) {
	f := newFixture(t, "gus_test")
	kb := &InlineKeyboard{Rows: [][]InlineButton{{{Text: "GetUser", Data: "ask:0"}}}}
	f.api.press(90, "stranger", "ask:0", kb)
	f.api.press(91, "gus_test", "ask:7", kb)
	f.api.press(92, "gus_test", "ask:0", nil) // too old: no buttons in the update
	eventually(t, "every press acknowledged", func() bool { _, cb := f.api.seen(); return len(cb) == 3 })
	time.Sleep(50 * time.Millisecond)
	if p := f.log.prompts(); len(p) != 0 {
		t.Fatalf("prompts = %+v", p)
	}
	edits, cb := f.api.seen()
	if len(edits) != 0 {
		t.Errorf("edits = %+v", edits)
	}
	if !strings.Contains(fmt.Sprint(cb[0]["text"]), "not allowed") || !strings.Contains(fmt.Sprint(cb[2]["text"]), "write your answer") {
		t.Errorf("notices = %+v", cb)
	}
}

func TestThePollAsksForPresses(t *testing.T) {
	// Without callback_query in allowed_updates Telegram never delivers one.
	if b := strings.Join(allowedUpdates, ","); b != "message,callback_query" {
		t.Errorf("allowed_updates = %s", b)
	}
}
