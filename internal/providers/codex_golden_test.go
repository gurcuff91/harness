package providers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gurcuff91/harness/types"
)

// Golden tests: they pin what Codex sends and what it makes of a stream, byte
// for byte, so moving the Responses dialect out of codex_oauth.go (into
// llm/openai_responses.go) is proven to change nothing for Codex.
// HARNESS_UPDATE_GOLDEN=1 rewrites the files (only when a change is intended).

func goldenHistories() map[string]*types.Request {
	img := types.ImageData{MimeType: "image/png", Base64: "iVBORw0KGgo="}
	call := types.ToolCall{ID: "call_abc123", Name: "Read", Input: json.RawMessage(`{"path":"/a.go"}`)}
	tools := []types.ToolDef{{Name: "Read", Description: "Read a file", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)}}
	user := types.NewUserTextMessage("<origin type=\"user\">\nfix it\n</origin>")
	asst := types.NewAssistantToolCallMessageWithOpenAIReplay("let me look", "thinking…", "rs_1:rs_2", "ENC-PAYLOAD", []types.ToolCall{call})
	res := types.NewToolResultMessage([]types.ToolResult{{ID: "call_abc123", Output: "package a"}})
	resImg := types.NewToolResultMessage([]types.ToolResult{{ID: "call_abc123", Output: "a screenshot", Images: []types.ImageData{img}}})
	final := types.NewAssistantTextMessage("done")
	noSig := types.NewAssistantToolCallMessageWithOpenAIReplay("", "local thinking", "", "", []types.ToolCall{call})
	return map[string]*types.Request{
		"plain":       {Model: "gpt-5", SystemPrompt: "be terse", Messages: []types.Message{user}, ThinkingLevel: "off"},
		"tool_loop":   {Model: "gpt-5", SystemPrompt: "sys", Messages: []types.Message{user, asst, res, final, types.NewUserTextMessage("again")}, Tools: tools, ThinkingLevel: "medium"},
		"image":       {Model: "gpt-5", Messages: []types.Message{types.NewUserImageMessage("what is it", []types.ImageData{img})}, ThinkingLevel: "xhigh"},
		"tool_image":  {Model: "gpt-5", SystemPrompt: "sys", Messages: []types.Message{user, asst, resImg}, Tools: tools, ThinkingLevel: "high"},
		"no_sig_drop": {Model: "gpt-5", Messages: []types.Message{user, noSig, res}, Tools: tools, ThinkingLevel: "max"},
	}
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", "responses", name)
	if os.Getenv("HARNESS_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("golden %s: %v (run with HARNESS_UPDATE_GOLDEN=1 once)", name, err)
	}
	if string(want) != string(got) {
		t.Errorf("%s differs from its golden file.\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func TestCodexRequestGolden(t *testing.T) {
	for name, req := range goldenHistories() {
		out, err := codexBodyForGolden(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		checkGolden(t, "codex_request_"+name+".json", out)
	}
}

// goldenStreamResult renders everything a parse produced: every emitted event
// and the returned response (or the error), as stable JSON.
func goldenStreamResult(t *testing.T, sse string, parse func(context.Context, *strings.Reader, types.StreamCallback) (*types.Response, error)) []byte {
	t.Helper()
	var events []types.StreamEvent
	resp, err := parse(context.Background(), strings.NewReader(sse), func(e types.StreamEvent) { events = append(events, e) })
	out := map[string]any{"events": events}
	if err != nil {
		out["error"] = err.Error()
	} else {
		out["response"] = resp
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	return append(b, '\n')
}

func codexStreamFixtures(t *testing.T) map[string]string {
	t.Helper()
	m := map[string]string{}
	files, _ := filepath.Glob(filepath.Join("testdata", "responses", "stream_*.sse"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		m[strings.TrimSuffix(filepath.Base(f), ".sse")] = string(b)
	}
	if len(m) == 0 {
		t.Fatal("no stream fixtures")
	}
	return m
}

func TestCodexStreamGolden(t *testing.T) {
	for name, sse := range codexStreamFixtures(t) {
		got := goldenStreamResult(t, sse, codexParseForGolden)
		checkGolden(t, "codex_"+name+".json", got)
	}
}
