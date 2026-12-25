package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/agent/resources"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/client"
	"github.com/gurcuff91/harness/logx"
)

// The HTTP frontier is strict: an invalid origin_attrs key is a 400 naming the
// key, on /prompt and /ask, and nothing reaches the session. A valid one is
// accepted.
func TestAnInvalidOriginAttrKeyIsA400(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer model.Close()
	if err := admin.RegisterOpenAI("oattrs", model.URL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider("oattrs") })
	a := agent.New(agent.AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil()})
	defer a.Close()
	srv, err := Start(a, "", ServerOptions{Logger: logx.NewNilLogger(), KeepAgentOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := client.New(srv.Addr())
	sess, err := c.CreateSession("oattrs/m", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	post := func(path string, body map[string]any) (int, string) {
		b, _ := json.Marshal(body)
		resp, err := http.Post("http://"+srv.Addr()+"/api/sessions/"+sess.ID+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	bad := map[string]any{"text": "hi", "origin": "kaiban", "origin_attrs": map[string]string{"id": "x", "Bad-Key": "y"}}
	for _, path := range []string{"/prompt", "/ask"} {
		code, body := post(path, bad)
		if code != http.StatusBadRequest || !strings.Contains(body, `\"Bad-Key\"`) {
			t.Errorf("%s: %d %s, want 400 naming the key", path, code, body)
		}
	}
	if msgs, _ := c.GetMessages(sess.ID); len(msgs) != 0 {
		t.Errorf("a rejected prompt reached the session: %d messages", len(msgs))
	}
	if code, body := post("/ask", map[string]any{"text": "hi", "origin": "kaiban", "origin_attrs": map[string]string{"id": "x"}}); code != http.StatusOK {
		t.Errorf("a valid origin_attrs: %d %s", code, body)
	}
}
