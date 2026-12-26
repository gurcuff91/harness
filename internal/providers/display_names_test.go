package providers

import "testing"

// The names a person reads (the TUI's /connect palette, the model picker's
// groups, GET /api/providers) say what the product or subscription is, not the
// mechanism; the pay-per-token APIs say "API" so they read apart from the
// subscriptions. The ids (--model, connect) are unchanged.
func TestBuiltinDisplayNames(t *testing.T) {
	want := map[string]string{
		"claude-oauth": "Claude Code",
		"codex-oauth":  "Codex (ChatGPT)",
		"meta-oauth":   "Muse Code",
		"meta":         "Meta Model API",
		"anthropic":    "Anthropic API",
		"openai":       "OpenAI API",
		"opencode-go":  "OpenCode Go",
		"synthetic":    "Synthetic",
		"minimax":      "MiniMax",
		"ollama-cloud": "Ollama Cloud",
		"ollama":       "Ollama",
	}
	claude, _ := NewClaudeOAuth()
	codex, _ := NewCodexOAuth()
	for _, p := range []Provider{claude, codex, NewMetaOAuth(), NewMeta(), NewAnthropic(), NewOpenAI(), NewOpenCodeGo(), NewSynthetic(), NewMiniMax(), NewOllamaCloud(), NewOllama()} {
		if got := p.DisplayName(); got != want[p.Name()] {
			t.Errorf("%s: DisplayName = %q, want %q", p.Name(), got, want[p.Name()])
		}
		delete(want, p.Name())
	}
	if len(want) != 0 {
		t.Errorf("not checked: %v", want)
	}
}
