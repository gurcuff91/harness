package acp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gurcuff91/harness/client"
	"github.com/gurcuff91/harness/types"
)

const askArgs = `{"question":"Which name?","options":["GetUser","LoadUser"]}`

func updates(t *testing.T, buf *bytes.Buffer) (kinds []string, text string) {
	for _, n := range decodeNotifications(t, buf) {
		u := n["params"].(map[string]any)["update"].(map[string]any)
		kinds = append(kinds, u["sessionUpdate"].(string))
		if u["sessionUpdate"] == "agent_message_chunk" {
			text += u["content"].(map[string]any)["text"].(string)
		}
	}
	return kinds, text
}

// The question is message text with its answers numbered: as a tool call the
// client would fold it away.
func TestAQuestionIsMessageText(t *testing.T) {
	const want = "Both work.\n\nWhich name?\n\n1. GetUser\n2. LoadUser\n"
	var live bytes.Buffer
	pumpEvents(newConn(nil, &live), "s", closedEvents(
		client.Event{Type: "text", Delta: "Both work."},
		client.Event{Type: "tool_start", ToolID: "a", ToolName: "Ask"},
		client.Event{Type: "tool_call", ToolID: "a", ToolName: "Ask", ToolArgs: askArgs},
		client.Event{Type: "tool_result", ToolID: "a", ToolName: "Ask", Output: "Question delivered."},
		client.Event{Type: "turn_end"}), false)
	var replay bytes.Buffer
	replayHistory(newConn(nil, &replay), "s", []types.Message{
		types.NewAssistantToolCallMessage("Both work.", "", "", []types.ToolCall{{ID: "a", Name: "Ask", Input: json.RawMessage(askArgs)}}),
		types.NewToolResultMessage([]types.ToolResult{{ID: "a", Output: "Question delivered."}}),
	})
	for name, buf := range map[string]*bytes.Buffer{"live": &live, "replay": &replay} {
		if kinds, text := updates(t, buf); text != want || strings.Contains(strings.Join(kinds, " "), "tool_call") {
			t.Errorf("%s: %v %q, want %q as message text only", name, kinds, text, want)
		}
	}
}

func TestARefusedAskIsAFailedToolCall(t *testing.T) {
	var buf bytes.Buffer
	pumpEvents(newConn(nil, &buf), "s", closedEvents(
		client.Event{Type: "tool_start", ToolID: "a", ToolName: "Ask"},
		client.Event{Type: "tool_call", ToolID: "a", ToolName: "Ask", ToolArgs: `{"question":"q"}`},
		client.Event{Type: "tool_result", ToolID: "a", ToolName: "Ask", Output: "options must…", IsError: true},
		client.Event{Type: "turn_end"}), false)
	if kinds, _ := updates(t, &buf); strings.Join(kinds, " ") != "tool_call tool_call_update tool_call_update" {
		t.Errorf("updates = %v", kinds)
	}
}

func closedEvents(evs ...client.Event) chan client.Event {
	ch := make(chan client.Event, len(evs))
	for _, e := range evs {
		ch <- e
	}
	close(ch)
	return ch
}
