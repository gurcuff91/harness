package llm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gurcuff91/harness/types"
)

// A thinking part a Responses backend issued (it carries an OpenAIItemID —
// sessions stored before v0.147.2 hold them) is not Anthropic's: its
// "signature" would be refused. It is left out; Anthropic's own thinking (no
// item id) still travels.
func TestAnthropicSkipsThinkingFromAResponsesBackend(t *testing.T) {
	m := types.Message{Role: types.RoleAssistant, Parts: []types.ContentPart{
		{Thinking: &types.ThinkingPart{Content: "theirs", Signature: "ENC-META", OpenAIItemID: "rs_1"}},
		{Thinking: &types.ThinkingPart{Content: "ours", Signature: "sig-anthropic"}},
		{Text: "answer"},
	}}
	var wire []string
	for _, raw := range TranslateMessageToAnthropic(m) {
		wire = append(wire, string(raw))
	}
	got := strings.Join(wire, "")
	if strings.Contains(got, "ENC-META") || strings.Contains(got, "theirs") {
		t.Errorf("a Responses payload reached Anthropic: %s", got)
	}
	var v map[string]any
	_ = json.Unmarshal([]byte(wire[0]), &v)
	if !strings.Contains(got, "sig-anthropic") || !strings.Contains(got, "answer") {
		t.Errorf("Anthropic's own thinking or the text was lost: %s", got)
	}
}
