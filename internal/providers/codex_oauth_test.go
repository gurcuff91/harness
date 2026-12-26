package providers

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/gurcuff91/harness/internal/oauthflow"
	"github.com/gurcuff91/harness/internal/providers/llm"
	"github.com/gurcuff91/harness/types"
)

// ── JWT account-id extraction (shared with oauthflow's own tests) ─────────

// makeIDToken builds a fake id_token JWT with the given claims map as its
// payload (header/signature are filler — ExtractChatGPTAccountID only decodes
// the payload).
func makeIDToken(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payload, _ := json.Marshal(claims)
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".fakesig"
}

func TestCodexModelMetadataUsesAdvertisedMaximumContext(t *testing.T) {
	// The Codex endpoint reports 272k as Luna's default and 872k as its
	// maximum. The experimental provider policy uses the latter as the active
	// local budget; OpenRouter's unrelated 1.05M deployment must not win.
	meta := llm.EnrichMeta(types.ModelMeta{
		ID:            "gpt-5.6-luna",
		DisplayName:   "GPT-5.6-Luna",
		ContextWindow: 872000,
	})
	if meta.ContextWindow != 872000 {
		t.Fatalf("context window = %d, want endpoint max 872000", meta.ContextWindow)
	}
}

// ── Request translation ───────────────────────────────────────────────────

func TestBuildCodexRequestThinkingLevels(t *testing.T) {
	cases := []struct {
		level string
		want  string // "" = field omitted
	}{
		{"low", "low"},
		{"medium", "medium"},
		{"high", "high"},
		{"xhigh", "high"}, // OpenAI has no xhigh — clamped
		{"off", ""},       // omitted — backend picks the model default
		{"", ""},          // unset — same
	}
	for _, c := range cases {
		wire, err := llm.ResponsesBody(codexResponsesRequest(&types.Request{Model: "gpt-5.4-codex", ThinkingLevel: c.level}, "sess"))
		if err != nil {
			t.Fatalf("level %q: unexpected error: %v", c.level, err)
		}
		var out struct {
			Reasoning *struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		if err := json.Unmarshal(wire, &out); err != nil {
			t.Fatal(err)
		}
		got := ""
		if out.Reasoning != nil {
			got = out.Reasoning.Effort
		}
		if got != c.want {
			t.Errorf("thinking level %q: reasoning.effort = %q, want %q", c.level, got, c.want)
		}
	}
}

// ── Account-id extraction fallbacks (Zed's three-level chain) ─────────────

func TestExtractChatGPTAccountIDFallbacks(t *testing.T) {
	tests := []struct {
		name   string
		claims map[string]any
		want   string
	}{
		{"top-level claim", map[string]any{"chatgpt_account_id": "acct-top"}, "acct-top"},
		{"namespaced auth claim", map[string]any{
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-ns"},
		}, "acct-ns"},
		{"organizations fallback", map[string]any{
			"organizations": []any{map[string]any{"id": "acct-org"}},
		}, "acct-org"},
		{"all three — top-level wins", map[string]any{
			"chatgpt_account_id":          "acct-top",
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-ns"},
			"organizations":               []any{map[string]any{"id": "acct-org"}},
		}, "acct-top"},
		{"none present", map[string]any{"sub": "user-1"}, ""},
	}
	for _, tc := range tests {
		payload, _ := json.Marshal(tc.claims)
		idToken := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." +
			base64.RawURLEncoding.EncodeToString(payload) + ".sig"
		if got := oauthflow.ExtractChatGPTAccountID(idToken); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	// Malformed/empty tokens extract to "".
	if got := oauthflow.ExtractChatGPTAccountID(""); got != "" {
		t.Errorf("empty id_token should give empty account id, got %q", got)
	}
	if got := oauthflow.ExtractChatGPTAccountID("not-a-jwt"); got != "" {
		t.Errorf("malformed id_token should give empty account id, got %q", got)
	}
}

func toolJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Codex's own thinking levels: no xhigh/max on its backend (both clamp to
// high), and "off" sends no reasoning object (the backend's default).
func TestCodexReasoningLevels(t *testing.T) {
	for level, want := range map[string]string{"low": "low", "medium": "medium", "high": "high", "xhigh": "high", "max": "high", "off": "", "": ""} {
		got := ""
		if r := codexReasoning(level, "gpt-5.4-codex"); r != nil {
			got = r.Effort
			if r.Summary != "" {
				t.Errorf("level %q: Codex sends no reasoning summary, got %q", level, r.Summary)
			}
		}
		if got != want {
			t.Errorf("level %q: effort = %q, want %q", level, got, want)
		}
	}
}
