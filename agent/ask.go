package agent

import (
	"strings"

	"github.com/gurcuff91/harness/agent/tools"
	"github.com/gurcuff91/harness/types"
)

// askEnabled reports whether this agent's sessions have the Ask tool.
func (a *Agent) askEnabled() bool {
	return a.opts.EnableAsk && a.isToolAllowed(tools.ToolAsk)
}

// asked returns the question(s) an answer of the model delivered with Ask, as
// text, or "" when it asked nothing. A call the tool refused (its result is an
// error) delivered nothing: the turn goes on and the model corrects it. An
// embedder's own tool named Ask, with EnableAsk off, never ends a turn.
func (s *Session) asked(resp *types.Response, results []types.ToolResult) string {
	if resp == nil || !s.agent.askEnabled() {
		return ""
	}
	failed := map[string]bool{}
	for _, r := range results {
		failed[r.ID] = r.IsErr
	}
	var out []string
	for _, c := range resp.ToolCalls {
		if isErr, ran := failed[c.ID]; c.Name != tools.ToolAsk || !ran || isErr {
			continue
		}
		if q, err := types.ParseQuestion(c.Input); err == nil {
			out = append(out, q.Text())
		}
	}
	return strings.Join(out, "\n\n")
}

// questionIn is the first call of an answer that asks a valid question.
func (s *Session) questionIn(resp *types.Response) (types.ToolCall, bool) {
	if !s.agent.askEnabled() {
		return types.ToolCall{}, false
	}
	for _, c := range resp.ToolCalls {
		if c.Name == tools.ToolAsk {
			if _, err := types.ParseQuestion(c.Input); err == nil {
				return c, true
			}
		}
	}
	return types.ToolCall{}, false
}

// withQuestion is a turn's final text when it ended with a question: a caller
// that only gets text (PromptAndWait, POST /ask) must not lose it.
func withQuestion(text, question string) string {
	if strings.TrimSpace(text) == "" {
		return question
	}
	return strings.TrimRight(text, "\n ") + "\n\n" + question
}
