package providers

import (
	"context"
	"encoding/json"
	"github.com/gurcuff91/harness/internal/config"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gurcuff91/harness/types"
)

// respFake is an OpenAI-Responses endpoint: the standard /models list and a
// /responses that records the body and answers a captured stream.
type respFake struct {
	*httptest.Server
	mu      sync.Mutex
	bodies  []string
	headers []http.Header
	paths   []string
}

func newRespFake(t *testing.T) *respFake {
	t.Helper()
	stream, err := os.ReadFile(filepath.Join("testdata", "responses", "stream_meta_tool_call.sse"))
	if err != nil {
		t.Fatal(err)
	}
	f := &respFake{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.bodies, f.headers, f.paths = append(f.bodies, string(b)), append(f.headers, r.Header.Clone()), append(f.paths, r.URL.Path)
		f.mu.Unlock()
		if r.Header.Get("X-Api-Key") != "k" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			io.WriteString(w, `{"object":"list","data":[{"id":"gpt-5.6-luna","object":"model"},{"id":"other-1","object":"model"}]}`)
		case "/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write(stream)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func newCustomResponsesFor(f *respFake) *CustomResponses {
	return NewCustomResponses("gw", types.CustomProvider{Type: "openai-responses", URL: f.URL + "/v1", Headers: map[string]string{"X-Api-Key": "k"}})
}

// A custom openai-responses provider: models from the standard list, the chat
// through the shared Responses dialect to <url>/responses with ONLY the
// configured headers, the level sent as it is, no Codex/Meta specifics.
func TestCustomResponsesModelsAndChat(t *testing.T) {
	f := newRespFake(t)
	p := newCustomResponsesFor(f)
	if !p.IsActive() || p.CredentialType() != types.CredTypeNone || p.Dialect() != DialectOpenAIResponses {
		t.Fatalf("identity: active=%v cred=%v dialect=%v", p.IsActive(), p.CredentialType(), p.Dialect())
	}
	metas, err := p.FetchModels()
	if err != nil || len(metas) != 2 || p.ModelMeta("gpt-5.6-luna") == nil {
		t.Fatalf("models = %v, %v", metas, err)
	}
	resp, err := p.CompleteStream(context.Background(), &types.Request{
		Model: "gpt-5.6-luna", SystemPrompt: "sys", ThinkingLevel: "xhigh",
		Messages: []types.Message{types.NewUserTextMessage("hi")},
		Tools:    []types.ToolDef{{Name: "get_time", Description: "t", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}, nil)
	if err != nil || len(resp.ToolCalls) != 1 {
		t.Fatalf("resp = %+v, %v", resp, err)
	}
	f.mu.Lock()
	body, h, path := f.bodies[len(f.bodies)-1], f.headers[len(f.headers)-1], f.paths[len(f.paths)-1]
	f.mu.Unlock()
	if path != "/v1/responses" {
		t.Errorf("path = %s", path)
	}
	var b map[string]any
	json.Unmarshal([]byte(body), &b)
	if r, _ := b["reasoning"].(map[string]any); r["effort"] != "xhigh" || r["summary"] != nil {
		t.Errorf("reasoning = %v, want the level as it is and no summary", b["reasoning"])
	}
	if b["prompt_cache_key"] != nil || b["safety_identifier"] != nil {
		t.Errorf("body carries what was not configured: %s", body)
	}
	if h.Get("X-Api-Key") != "k" || h.Get("Authorization") != "" || h.Get("Originator") != "" {
		t.Errorf("headers = %v", h)
	}
}

// "off" (and no level) sends no reasoning object: the backend's own default.
func TestCustomResponsesOffSendsNoReasoning(t *testing.T) {
	for _, level := range []string{"off", ""} {
		if r := customResponsesReasoning(level, "m"); r != nil {
			t.Errorf("level %q: reasoning = %+v, want none", level, r)
		}
	}
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		if r := customResponsesReasoning(level, "m"); r == nil || r.Effort != level || r.Summary != "" {
			t.Errorf("level %q: reasoning = %+v", level, r)
		}
	}
}

// Its upstream is the declared endpoint with its headers: a chain C → B → A.
func TestCustomResponsesUpstream(t *testing.T) {
	f := newRespFake(t)
	up, err := newCustomResponsesFor(f).Upstream()
	if err != nil || up.BaseURL != f.URL+"/v1" || up.Headers["X-Api-Key"] != "k" || up.Rewrite != nil {
		t.Fatalf("upstream = %+v, %v", up, err)
	}
	for path, ok := range map[string]bool{"POST /responses": true, "GET /models": true, "GET /models/x": true, "POST /chat/completions": false} {
		m, p, _ := strings.Cut(path, " ")
		if up.Allowed(m, p) != ok {
			t.Errorf("%s allowed = %v", path, !ok)
		}
	}
}

// Declared in settings it is built from the collection; registered from code
// it can be unregistered; a built-in name is refused.
func TestCustomResponsesRegistration(t *testing.T) {
	ps := buildCustomProviders(map[string]config.CustomProvider{
		"gw":  {Type: "openai-responses", URL: "http://x/v1"},
		"off": {Type: "openai-responses", URL: "http://x/v1", Disabled: true},
	})
	if len(ps) != 1 || ps[0].Name() != "gw" || ps[0].Dialect() != DialectOpenAIResponses {
		t.Fatalf("built = %v", ps)
	}
	if _, ok := ps[0].(*CustomResponses); !ok {
		t.Fatalf("type = %T", ps[0])
	}
	if err := RegisterResponses("codex-oauth", "http://x", "", nil, nil); err == nil {
		t.Error("a built-in name was accepted")
	}
	if err := RegisterResponses("sdk-resp", "http://x/v1", "SDK", map[string]string{"X-Api-Key": "k"}, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Unregister("sdk-resp") })
	p := Find("sdk-resp")
	if p == nil || p.DisplayName() != "SDK" || p.Dialect() != DialectOpenAIResponses {
		t.Fatalf("registered = %v", p)
	}
	if err := RegisterResponses("sdk-resp", "http://y", "", nil, nil); err == nil {
		t.Error("a duplicate was accepted")
	}
	if err := Unregister("sdk-resp"); err != nil {
		t.Fatal(err)
	}
}
