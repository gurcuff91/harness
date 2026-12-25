package rpc

import (
	"strings"
	"testing"

	"github.com/gurcuff91/harness/agent"
)

// The RPC frontier is strict: an invalid origin_attrs key is invalid params
// naming the key, for session/prompt and session/ask, and nothing is queued.
// A valid one is accepted as before.
func TestAnInvalidOriginAttrKeyIsRejectedOverRPC(t *testing.T) {
	model := taskGateway(t)
	c := start(t)
	c.initialize(memStoreConfig())
	var d agent.SessionDetail
	c.must("session/new", SessionNewParams{CWD: t.TempDir(), Model: model}, &d)
	for _, method := range []string{"session/prompt", "session/ask"} {
		je := c.fail(method, SessionPromptParams{ID: d.ID, Text: "hi", Origin: "kaiban", OriginAttrs: map[string]string{"id": "x", "Bad-Key": "y"}}, CodeInvalid, "invalid")
		if !strings.Contains(je.Message, `"Bad-Key"`) {
			t.Errorf("%s: message %q does not name the key", method, je.Message)
		}
	}
	var msgs struct {
		Messages []any `json:"messages"`
	}
	c.must("session/messages", SessionIDParams{ID: d.ID}, &msgs)
	if len(msgs.Messages) != 0 {
		t.Errorf("a rejected prompt reached the session: %d messages", len(msgs.Messages))
	}
	c.must("session/prompt", SessionPromptParams{ID: d.ID, Text: "hi", Origin: "kaiban", OriginAttrs: map[string]string{"id": "x"}}, nil)
}
