package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gurcuff91/harness/client"
	"github.com/gurcuff91/harness/internal/tui/ansi"
	"github.com/gurcuff91/harness/types"
)

const askArgs = `{"question":"Which name?","options":["GetUser","LoadUser"]}`

func shown(tu *TUI) string { return ansi.StripEscapes(strings.Join(tu.history.Render(80), "\n")) }

// The question and its numbered answers are shown, live and in a reloaded
// history alike, without the tool's own result.
func TestAQuestionIsShownWithItsAnswers(t *testing.T) {
	const want = "? Ask Which name?\n  1. GetUser\n  2. LoadUser"
	live := newTestTUIForEvents()
	ch := feed([]client.Event{
		{Type: "turn_start"},
		{Type: "text", Delta: "Both work."},
		{Type: "tool_start", ToolID: "a", ToolName: "Ask"},
		{Type: "tool_args", ToolID: "a", Delta: askArgs},
		{Type: "tool_call", ToolID: "a", ToolName: "Ask", ToolArgs: askArgs},
		{Type: "tool_result", ToolID: "a", ToolName: "Ask", Output: "Question delivered.", Duration: 0.01},
		{Type: "turn_end"},
	})
	close(ch)
	live.consumeEvents(context.Background(), ch)

	replay := resumedTUIWith(t, "mm", func(i int, m *types.Message) {
		if i == 0 {
			*m = types.NewAssistantToolCallMessage("Both work.", "", "", []types.ToolCall{{ID: "a", Name: "Ask", Input: json.RawMessage(askArgs)}})
			return
		}
		*m = types.NewToolResultMessage([]types.ToolResult{{ID: "a", Output: "Question delivered."}})
	})
	replay.renderHistory()
	for name, tu := range map[string]*TUI{"live": live, "replay": replay} {
		if got := shown(tu); !strings.Contains(got, want) || strings.Contains(got, "delivered") || !strings.Contains(got, "Both work.") {
			t.Errorf("%s:\n%s\nwant:\n%s", name, got, want)
		}
	}
}

func TestARefusedAskIsShownAsAFailedTool(t *testing.T) {
	tu := newTestTUIForEvents()
	args := `{"question":"Which?","options":["one"]}`
	ch := feed([]client.Event{
		{Type: "tool_start", ToolID: "a", ToolName: "Ask"},
		{Type: "tool_call", ToolID: "a", ToolName: "Ask", ToolArgs: args},
		{Type: "tool_result", ToolID: "a", ToolName: "Ask", Output: "options must have 2 to 4 answers, got 1", IsError: true},
	})
	close(ch)
	tu.consumeEvents(context.Background(), ch)
	if got := shown(tu); !strings.Contains(got, "got 1") || strings.Contains(got, "1. one") {
		t.Errorf("shown:\n%s", got)
	}
}
