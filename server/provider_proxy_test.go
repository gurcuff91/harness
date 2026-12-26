package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/agent/resources"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/configstore"
	"github.com/gurcuff91/harness/internal/config"
	"github.com/gurcuff91/harness/internal/providers"
	"github.com/gurcuff91/harness/logx"
	"github.com/gurcuff91/harness/types"
)

// seenReq is what the fake upstream actually received.
type seenReq struct {
	Method, Path, RawPath, Query string
	Header                       http.Header
	Body                         []byte
}

// fakeUpstream is a provider's "native API": records every request and answers
// through the supplied handler.
type fakeUpstream struct {
	*httptest.Server
	mu   sync.Mutex
	seen []seenReq
}

func newFakeUpstream(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body []byte)) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.seen = append(f.seen, seenReq{r.Method, r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Clone(), b})
		f.mu.Unlock()
		h(w, r, b)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeUpstream) last(t *testing.T) seenReq {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) == 0 {
		t.Fatal("the upstream received nothing")
	}
	return f.seen[len(f.seen)-1]
}

func (f *fakeUpstream) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.seen) }

var proxySeq atomic.Int64

// proxyEnv starts a server whose agent has a custom OpenAI-compatible provider
// pointing at up, authenticated by a static secret header. Returns the server
// and the provider name.
func proxyEnv(t *testing.T, up *fakeUpstream, opts ServerOptions) (*Server, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	name := fmt.Sprintf("pxy-%d", proxySeq.Add(1))
	if err := admin.RegisterOpenAI(name, up.URL,
		admin.ProviderWithHeaders(map[string]string{"X-Api-Key": "SECRET-UPSTREAM-KEY"}),
		admin.ProviderWithFetchModels(func() ([]types.ModelMeta, error) { return []types.ModelMeta{{ID: "m"}}, nil }),
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider(name) })
	a := agent.New(agent.AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil()})
	t.Cleanup(func() { a.Close() })
	opts.Logger = logx.NewNilLogger()
	opts.KeepAgentOpen = true
	srv, err := Start(a, "", opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv, name
}

func proxyURL(srv *Server, name, path string) string {
	return "http://" + srv.Addr() + "/api/providers/" + name + "/proxy" + path
}

func do(t *testing.T, method, url string, body string, hdr map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// The proxy forwards the caller's body verbatim to <base URL><path>, applies the
// provider's own credentials, drops the caller's, and returns the upstream's
// status, headers and body untouched.
func TestProxyForwardsBodyAuthAndResponse(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("X-Ratelimit-Remaining", "41")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		w.Write([]byte(`{"id":"cmpl-1","echo":true}`))
	})
	srv, name := proxyEnv(t, up, ServerOptions{})

	const reqBody = `{"model":"m","messages":[{"role":"user","content":"hi <b> & ünï"}],"max_tokens":5}`
	resp, body := do(t, "POST", proxyURL(srv, name, "/chat/completions?x=1"), reqBody, map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer CALLER-KEY-MUST-NOT-LEAK",
		"X-Api-Key":     "CALLER-XKEY",
		"Cookie":        "session=abc",
		"Origin":        "http://evil.example",
		"X-Custom":      "kept",
	})
	if resp.StatusCode != 200 || string(body) != `{"id":"cmpl-1","echo":true}` {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Ratelimit-Remaining") != "41" {
		t.Error("upstream response headers must pass through")
	}
	got := up.last(t)
	if got.Method != "POST" || got.Path != "/chat/completions" || got.Query != "x=1" {
		t.Errorf("upstream saw %s %s ?%s", got.Method, got.Path, got.Query)
	}
	if string(got.Body) != reqBody {
		t.Errorf("body altered:\n got %s\nwant %s", got.Body, reqBody)
	}
	if got.Header.Get("X-Api-Key") != "SECRET-UPSTREAM-KEY" {
		t.Errorf("provider credential not applied: %q", got.Header.Get("X-Api-Key"))
	}
	for _, h := range []string{"Authorization", "Cookie", "Origin"} {
		if v := got.Header.Get(h); v != "" {
			t.Errorf("caller's %s leaked upstream: %q", h, v)
		}
	}
	if got.Header.Get("X-Custom") != "kept" {
		t.Error("ordinary caller headers must be forwarded")
	}
	if strings.Contains(string(body), "SECRET-UPSTREAM-KEY") {
		t.Error("credential in a response body")
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			if strings.Contains(v, "SECRET-UPSTREAM-KEY") {
				t.Errorf("credential in response header %s", k)
			}
		}
	}
}

// An upstream error is the upstream's, not harness's: status and body as-is.
func TestProxyPassesUpstreamErrorsThrough(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(429)
		w.Write([]byte(`{"error":{"type":"rate_limit"}}`))
	})
	srv, name := proxyEnv(t, up, ServerOptions{})
	resp, body := do(t, "POST", proxyURL(srv, name, "/chat/completions"), `{}`, nil)
	if resp.StatusCode != 429 || string(body) != `{"error":{"type":"rate_limit"}}` {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
}

// SSE arrives event by event as the upstream emits it — not buffered to the end.
func TestProxyStreamsSSEIncrementally(t *testing.T) {
	release := make(chan struct{})
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"n\":1}\n\n")
		w.(http.Flusher).Flush()
		<-release
		fmt.Fprint(w, "data: {\"n\":2}\n\ndata: [DONE]\n\n")
	})
	srv, name := proxyEnv(t, up, ServerOptions{})

	resp, err := http.Post(proxyURL(srv, name, "/chat/completions"), "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	br := bufio.NewReader(resp.Body)
	first := make(chan string, 1)
	go func() { l, _ := br.ReadString('\n'); first <- l }()
	select {
	case l := <-first:
		if l != "data: {\"n\":1}\n" {
			t.Fatalf("first line = %q", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first event not delivered while the upstream is still streaming — the proxy is buffering")
	}
	close(release)
	rest, _ := io.ReadAll(br)
	if !strings.Contains(string(rest), `{"n":2}`) || !strings.Contains(string(rest), "[DONE]") {
		t.Errorf("rest = %q", rest)
	}
}

// Closing the connection cancels the upstream call.
func TestProxyCancelsUpstreamWhenCallerLeaves(t *testing.T) {
	upstreamDone := make(chan struct{})
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"n\":1}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // returns only when the proxy drops its upstream connection
		close(upstreamDone)
	})
	srv, name := proxyEnv(t, up, ServerOptions{})

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", proxyURL(srv, name, "/chat/completions"), strings.NewReader(`{}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bufio.NewReader(resp.Body).ReadString('\n')
	cancel()
	resp.Body.Close()
	select {
	case <-upstreamDone:
	case <-time.After(3 * time.Second):
		t.Fatal("the upstream call was not cancelled when the caller disconnected")
	}
}

// A silent upstream stream is aborted by the idle watchdog, and the caller sees
// a broken stream rather than one that merely ends.
func TestProxyIdleStreamIsAborted(t *testing.T) {
	old := proxyIdleTimeout
	proxyIdleTimeout = 200 * time.Millisecond
	t.Cleanup(func() { proxyIdleTimeout = old })
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"n\":1}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	srv, name := proxyEnv(t, up, ServerOptions{})
	resp, err := http.Post(proxyURL(srv, name, "/chat/completions"), "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	done := make(chan error, 1)
	go func() { _, err := io.ReadAll(resp.Body); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("an idle-aborted stream must surface as a read error, not a clean EOF")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("idle upstream never aborted")
	}
}

func TestProxyHarnessErrors(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) { w.Write([]byte(`{}`)) })
	srv, name := proxyEnv(t, up, ServerOptions{ProxyMaxBodyBytes: 1024})
	n0 := up.count()

	for _, tc := range []struct {
		name, method, path, body string
		want                     int
	}{
		{"unknown provider", "POST", "/api/providers/nope/proxy/chat/completions", `{}`, 404},
		{"path not allowed", "POST", "/api/providers/" + name + "/proxy/admin/keys", `{}`, 403},
		{"method not allowed", "DELETE", "/api/providers/" + name + "/proxy/chat/completions", ``, 403},
		{"dot segments", "POST", "/api/providers/" + name + "/proxy/chat/../admin", `{}`, 400},
		{"encoded slash", "POST", "/api/providers/" + name + "/proxy/chat%2F..%2Fadmin", `{}`, 400},
		{"oversize body", "POST", "/api/providers/" + name + "/proxy/chat/completions", strings.Repeat("x", 2048), 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, "http://"+srv.Addr()+tc.path, strings.NewReader(tc.body))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d (%s), want %d", resp.StatusCode, b, tc.want)
			}
			if !bytes.Contains(b, []byte(`"message"`)) {
				t.Errorf("not harness's error shape: %s", b)
			}
		})
	}
	if up.count() != n0 {
		t.Error("a rejected request still reached the upstream")
	}
}

// A provider that isn't connected is a 409, and nothing is sent.
func TestProxyInactiveProviderIs409(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "")
	a := agent.New(agent.AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil()})
	defer a.Close()
	srv, err := Start(a, "", ServerOptions{Logger: logx.NewNilLogger(), KeepAgentOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	// minimax has no credentials in this isolated HOME.
	resp, b := do(t, "POST", "http://"+srv.Addr()+"/api/providers/minimax/proxy/chat/completions", `{}`, nil)
	if resp.StatusCode != 409 || !strings.Contains(string(b), "connect") {
		t.Fatalf("status=%d body=%s; want 409 with an actionable message", resp.StatusCode, b)
	}
}

// Nothing session-shaped is created.
func TestProxyCreatesNoSession(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) { w.Write([]byte(`{}`)) })
	srv, name := proxyEnv(t, up, ServerOptions{})
	list := func() string {
		_, b := do(t, "GET", "http://"+srv.Addr()+"/api/sessions", "", nil)
		return string(b)
	}
	before := list()
	do(t, "POST", proxyURL(srv, name, "/chat/completions"), `{}`, nil)
	if after := list(); after != before {
		t.Errorf("session list changed: %s → %s", before, after)
	}
}

// A provider registered at runtime is reachable without any other change, and
// is gone once unregistered.
func TestProxyRuntimeRegisteredProvider(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) { w.Write([]byte(`{"ok":1}`)) })
	srv, _ := proxyEnv(t, up, ServerOptions{})
	late := fmt.Sprintf("late-%d", proxySeq.Add(1))
	if resp, _ := do(t, "POST", proxyURL(srv, late, "/chat/completions"), `{}`, nil); resp.StatusCode != 404 {
		t.Fatalf("before registering: %d", resp.StatusCode)
	}
	if err := admin.RegisterOpenAI(late, up.URL, admin.ProviderWithFetchModels(func() ([]types.ModelMeta, error) { return nil, nil })); err != nil {
		t.Fatal(err)
	}
	resp, b := do(t, "POST", proxyURL(srv, late, "/chat/completions"), `{}`, nil)
	if resp.StatusCode != 200 || string(b) != `{"ok":1}` {
		t.Fatalf("after registering: %d %s", resp.StatusCode, b)
	}
	admin.UnregisterProvider(late)
	if resp, _ := do(t, "POST", proxyURL(srv, late, "/chat/completions"), `{}`, nil); resp.StatusCode != 404 {
		t.Errorf("after unregistering: %d", resp.StatusCode)
	}
}

// Concurrent calls are served in parallel (one slow call doesn't hold another).
func TestProxyConcurrentCallsDontBlockEachOther(t *testing.T) {
	gate := make(chan struct{})
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if string(body) == "slow" {
			<-gate
		}
		w.Write([]byte(`{}`))
	})
	srv, name := proxyEnv(t, up, ServerOptions{})
	slowDone := make(chan struct{})
	go func() { do(t, "POST", proxyURL(srv, name, "/chat/completions"), "slow", nil); close(slowDone) }()
	time.Sleep(100 * time.Millisecond)
	fast := make(chan struct{})
	go func() { do(t, "POST", proxyURL(srv, name, "/chat/completions"), "fast", nil); close(fast) }()
	select {
	case <-fast:
	case <-time.After(3 * time.Second):
		t.Fatal("a fast call waited on a slow one")
	}
	close(gate)
	<-slowDone
}

func TestProxyGetModels(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"id":"m"}]}`))
	})
	srv, name := proxyEnv(t, up, ServerOptions{})
	resp, b := do(t, "GET", proxyURL(srv, name, "/models"), "", nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"id":"m"`) {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if got := up.last(t); got.Method != "GET" || got.Path != "/models" {
		t.Errorf("upstream saw %s %s", got.Method, got.Path)
	}
}

var _ = json.Marshal

// ── native providers, end to end through the server ──────────────────────

// nativeServer swaps in fresh credential stores holding the given credentials,
// builds the real providers (so their Upstream() resolves those credentials),
// points them at up, and serves them.
func nativeServer(t *testing.T, up *fakeUpstream, creds map[string]config.ProviderCredential) *Server {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY"} {
		t.Setenv(k, "")
	}
	t.Cleanup(config.SwapStoresForTest(configstore.NewInMemoryStore(), configstore.NewInMemoryStore()))
	for name, c := range creds {
		if err := config.GetCredentialsManager().SetCredential(name, c); err != nil {
			t.Fatal(err)
		}
	}
	oauth, _ := providers.NewClaudeOAuth()
	codex, _ := providers.NewCodexOAuth()
	list := []providers.Provider{
		providers.RedirectForTest(oauth, up.URL),
		providers.RedirectForTest(codex, up.URL),
		providers.RedirectForTest(providers.NewAnthropic(), up.URL),
	}
	t.Cleanup(providers.SetForTest(list))
	a := agent.New(agent.AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil()})
	t.Cleanup(func() { a.Close() })
	srv, err := Start(a, "", ServerOptions{Logger: logx.NewNilLogger(), KeepAgentOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv
}

func freshOAuth(token string) config.ProviderCredential {
	return config.ProviderCredential{Type: "oauth", AccessToken: token, RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
}

// claude-oauth, streaming: the caller sends a plain Anthropic request with its
// own tool names; the backend sees Claude Code's request (identity block,
// WebFetch, token, billing header) and the stream that comes back carries the
// caller's tool names again.
func TestProxyClaudeOAuthEndToEnd(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Request-Id", "req_123")
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\"}}\n\n")
		io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"WebFetch\",\"input\":{}}}\n\n")
		io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"url\\\":\\\"WebFetch\\\"}\"}}\n\n")
		io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t2\",\"name\":\"mcp__x__KaibanAPI\",\"input\":{}}}\n\n")
		io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	srv := nativeServer(t, up, map[string]config.ProviderCredential{"claude-oauth": freshOAuth("CLAUDE-OAUTH-TOKEN")})

	body := `{"model":"claude-sonnet-5","max_tokens":50,"stream":true,"system":"Be terse.",
	  "messages":[{"role":"user","content":"get it"}],
	  "tools":[{"name":"Fetch","description":"d","input_schema":{"type":"object"}},{"name":"KaibanAPI","description":"d","input_schema":{"type":"object"}}]}`
	resp, got := do(t, "POST", "http://"+srv.Addr()+"/api/providers/claude-oauth/proxy/v1/messages", body,
		map[string]string{"Authorization": "Bearer caller", "x-api-key": "caller", "anthropic-version": "2023-06-01", "anthropic-beta": "my-beta-1"})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, got)
	}

	seen := up.last(t)
	if seen.Path != "/v1/messages" {
		t.Errorf("upstream path = %s", seen.Path)
	}
	if seen.Header.Get("Authorization") != "Bearer CLAUDE-OAUTH-TOKEN" || seen.Header.Get("X-Api-Key") != "" {
		t.Errorf("auth = %q / x-api-key %q", seen.Header.Get("Authorization"), seen.Header.Get("X-Api-Key"))
	}
	if beta := seen.Header.Get("Anthropic-Beta"); !strings.Contains(beta, "oauth-2025-04-20") || !strings.Contains(beta, "my-beta-1") {
		t.Errorf("anthropic-beta = %q: want the provider's betas AND the caller's merged", beta)
	}
	if seen.Header.Get("X-Anthropic-Billing-Header") == "" {
		t.Error("billing header missing")
	}
	var sent struct {
		System []struct{ Text string }
		Tools  []struct{ Name string }
	}
	json.Unmarshal(seen.Body, &sent)
	if len(sent.System) != 2 || !strings.HasPrefix(sent.System[0].Text, "You are Claude Code") || sent.System[1].Text != "Be terse." {
		t.Errorf("system sent upstream = %+v", sent.System)
	}
	if len(sent.Tools) != 2 || sent.Tools[0].Name != "WebFetch" || sent.Tools[1].Name != "mcp__x__KaibanAPI" {
		t.Errorf("tools sent upstream = %+v", sent.Tools)
	}

	// The stream the caller gets speaks ITS tool names, framing intact.
	s := string(got)
	if !strings.Contains(s, `"name":"Fetch"`) || !strings.Contains(s, `"name":"KaibanAPI"`) ||
		strings.Contains(s, `"name":"WebFetch"`) || strings.Contains(s, "mcp__x__") {
		t.Errorf("tool names not mapped back in the stream:\n%s", s)
	}
	if !strings.Contains(s, `\"url\":\"WebFetch\"`) {
		t.Errorf("tool ARGUMENT text must be left alone:\n%s", s)
	}
	if !strings.Contains(s, "event: message_start") || !strings.Contains(s, "event: message_stop") {
		t.Errorf("SSE framing lost:\n%s", s)
	}
	if resp.Header.Get("Request-Id") != "req_123" {
		t.Error("upstream response headers must pass through")
	}
	if strings.Contains(s, "CLAUDE-OAUTH-TOKEN") {
		t.Error("token in the response")
	}
}

// claude-oauth, non-streaming: a JSON message comes back with the caller's names.
func TestProxyClaudeOAuthNonStreaming(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"m","content":[{"type":"tool_use","id":"t","name":"WebFetch","input":{}}],"usage":{"input_tokens":3}}`)
	})
	srv := nativeServer(t, up, map[string]config.ProviderCredential{"claude-oauth": freshOAuth("tok")})
	resp, got := do(t, "POST", "http://"+srv.Addr()+"/api/providers/claude-oauth/proxy/v1/messages",
		`{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(got), `"name":"Fetch"`) || !strings.Contains(string(got), `"input_tokens":3`) {
		t.Fatalf("%d %s", resp.StatusCode, got)
	}
}

// A malformed body for claude-oauth is the caller's 400, before anything is sent.
func TestProxyClaudeOAuthBadBodyIs400(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {})
	srv := nativeServer(t, up, map[string]config.ProviderCredential{"claude-oauth": freshOAuth("tok")})
	resp, b := do(t, "POST", "http://"+srv.Addr()+"/api/providers/claude-oauth/proxy/v1/messages", `not json`, nil)
	if resp.StatusCode != 400 || up.count() != 0 {
		t.Fatalf("status=%d upstream calls=%d body=%s", resp.StatusCode, up.count(), b)
	}
}

// codex-oauth: identity headers only; the body is the caller's, byte for byte.
func TestProxyCodexOAuth(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
	})
	srv := nativeServer(t, up, map[string]config.ProviderCredential{
		"codex-oauth": {Type: "oauth", AccessToken: "CODEX-TOKEN", RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), AccountID: "acct-9"},
	})
	const body = `{"model":"gpt","instructions":"x","input":[],"stream":true,"store":false}`
	resp, got := do(t, "POST", "http://"+srv.Addr()+"/api/providers/codex-oauth/proxy/responses", body,
		map[string]string{"ChatGPT-Account-ID": "caller-acct", "Authorization": "Bearer caller"})
	if resp.StatusCode != 200 || !strings.Contains(string(got), "response.completed") {
		t.Fatalf("%d %s", resp.StatusCode, got)
	}
	seen := up.last(t)
	if seen.Path != "/backend-api/codex/responses" {
		t.Errorf("path = %s", seen.Path)
	}
	if string(seen.Body) != body {
		t.Errorf("body must be untouched:\n got %s", seen.Body)
	}
	for h, want := range map[string]string{
		"Authorization": "Bearer CODEX-TOKEN", "Originator": "", "Chatgpt-Account-Id": "acct-9",
	} {
		got := seen.Header.Get(h)
		if want == "" && got == "" {
			t.Errorf("header %s missing", h)
		}
		if want != "" && got != want {
			t.Errorf("header %s = %q, want %q", h, got, want)
		}
	}
	if seen.Header.Get("Session-Id") == "" || !strings.HasPrefix(seen.Header.Get("User-Agent"), "codex_cli_rs/") {
		t.Errorf("identity headers: session-id=%q ua=%q", seen.Header.Get("Session-Id"), seen.Header.Get("User-Agent"))
	}
}

// anthropic (API key): x-api-key from the store, anthropic-version only as a
// default (a pinned one is kept), body verbatim, count_tokens allowed.
func TestProxyAnthropicAPIKey(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"input_tokens":7}`)
	})
	srv := nativeServer(t, up, map[string]config.ProviderCredential{"anthropic": {Type: "api_key", APIKey: "sk-ant-STORED"}})
	const body = `{"model":"m","messages":[{"role":"user","content":"a < b"}]}`

	resp, got := do(t, "POST", "http://"+srv.Addr()+"/api/providers/anthropic/proxy/v1/messages/count_tokens", body, nil)
	if resp.StatusCode != 200 || string(got) != `{"input_tokens":7}` {
		t.Fatalf("%d %s", resp.StatusCode, got)
	}
	seen := up.last(t)
	if seen.Header.Get("X-Api-Key") != "sk-ant-STORED" || seen.Header.Get("Anthropic-Version") != "2023-06-01" || string(seen.Body) != body {
		t.Errorf("x-api-key=%q version=%q body=%s", seen.Header.Get("X-Api-Key"), seen.Header.Get("Anthropic-Version"), seen.Body)
	}
	do(t, "POST", "http://"+srv.Addr()+"/api/providers/anthropic/proxy/v1/messages", body, map[string]string{"anthropic-version": "2099-01-01", "x-api-key": "caller"})
	if v := up.last(t).Header.Get("Anthropic-Version"); v != "2099-01-01" {
		t.Errorf("a version pinned by the caller must be kept, got %q", v)
	}
	if k := up.last(t).Header.Get("X-Api-Key"); k != "sk-ant-STORED" {
		t.Errorf("x-api-key = %q: the caller's key must be replaced by the stored one", k)
	}
}

// An OAuth provider with no credentials is a 409, not a request to Anthropic.
func TestProxyOAuthWithoutCredentialsIs409(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {})
	srv := nativeServer(t, up, nil)
	for _, name := range []string{"claude-oauth", "codex-oauth", "anthropic"} {
		resp, b := do(t, "POST", "http://"+srv.Addr()+"/api/providers/"+name+"/proxy/v1/messages", `{}`, nil)
		if resp.StatusCode != 409 {
			t.Errorf("%s: status %d (%s), want 409", name, resp.StatusCode, b)
		}
	}
	if up.count() != 0 {
		t.Error("an unconnected provider still reached the upstream")
	}
}

// The hand-written OpenAPI spec documents the proxy and stays valid.
func TestOpenAPISpecDocumentsProviderProxy(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal([]byte(openAPISpecJSON("127.0.0.1:0")), &spec); err != nil {
		t.Fatalf("spec is not valid JSON: %v", err)
	}
	ops := spec.Paths["/api/providers/{name}/proxy/{path}"]
	for _, m := range []string{"post", "get"} {
		if _, ok := ops[m]; !ok {
			t.Errorf("spec lacks %s /api/providers/{name}/proxy/{path}", m)
		}
	}
}

// ── MiniMax-style backends: reasoning_split ──────────────────────────────

// miniMaxLike behaves like MiniMax's API: with "reasoning_split": true the
// thinking goes to reasoning_content and content is the bare answer; without
// it the thinking comes INLINE as <think>…</think> inside content.
func miniMaxLike(t *testing.T) *fakeUpstream {
	return newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Stream         bool  `json:"stream"`
			ReasoningSplit *bool `json:"reasoning_split"`
		}
		json.Unmarshal(body, &req)
		split := req.ReasoningSplit != nil && *req.ReasoningSplit
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			if split {
				io.WriteString(w, `data: {"choices":[{"delta":{"reasoning_content":"need to say pong"}}]}`+"\n\n")
				io.WriteString(w, `data: {"choices":[{"delta":{"content":"pong"}}]}`+"\n\n")
			} else {
				io.WriteString(w, `data: {"choices":[{"delta":{"content":"<think>need to say pong</think>\n\npong"}}]}`+"\n\n")
			}
			io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if split {
			io.WriteString(w, `{"choices":[{"message":{"content":"pong","reasoning_content":"need to say pong"}}]}`)
		} else {
			io.WriteString(w, `{"choices":[{"message":{"content":"<think>need to say pong</think>\n\npong"}}]}`)
		}
	})
}

// A consumer that knows nothing about reasoning_split gets a clean answer from
// a MiniMax-compatible provider — stream and non-stream — and the caller's own
// body otherwise reaches the backend untouched.
func TestProxyInjectsReasoningSplitForDeclaredProvider(t *testing.T) {
	up := miniMaxLike(t)
	t.Setenv("HOME", t.TempDir())
	name := fmt.Sprintf("mm-like-%d", proxySeq.Add(1))
	if err := admin.RegisterOpenAI(name, up.URL, admin.ProviderWithReasoningSplit(),
		admin.ProviderWithFetchModels(func() ([]types.ModelMeta, error) { return []types.ModelMeta{{ID: "m"}}, nil })); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider(name) })
	a := agent.New(agent.AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil()})
	t.Cleanup(func() { a.Close() })
	srv, err := Start(a, "", ServerOptions{Logger: logx.NewNilLogger(), KeepAgentOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	const plain = `{"model":"m","max_tokens":50,"messages":[{"role":"user","content":"Say pong"}]}`
	_, body := do(t, "POST", proxyURL(srv, name, "/chat/completions"), plain, nil)
	if strings.Contains(string(body), "<think>") || !strings.Contains(string(body), `"content":"pong"`) {
		t.Errorf("non-stream answer carries the thinking inline: %s", body)
	}
	if !strings.Contains(string(body), "reasoning_content") {
		t.Errorf("the thinking should still be available in reasoning_content: %s", body)
	}
	// the backend saw the caller's body plus the flag, nothing else changed
	var sent map[string]any
	json.Unmarshal(up.last(t).Body, &sent)
	if sent["reasoning_split"] != true || sent["model"] != "m" || sent["max_tokens"] != float64(50) {
		t.Errorf("backend received %s", up.last(t).Body)
	}

	_, sse := do(t, "POST", proxyURL(srv, name, "/chat/completions"), `{"model":"m","stream":true,"messages":[{"role":"user","content":"Say pong"}]}`, nil)
	if strings.Contains(string(sse), "<think>") || !strings.Contains(string(sse), `"content":"pong"`) {
		t.Errorf("streamed answer carries the thinking inline: %s", sse)
	}

	// An explicit reasoning_split:false from the caller is honored.
	_, raw := do(t, "POST", proxyURL(srv, name, "/chat/completions"), `{"model":"m","reasoning_split":false,"messages":[{"role":"user","content":"x"}]}`, nil)
	if !strings.Contains(string(raw), "<think>") {
		t.Errorf("the caller's explicit false was overridden: %s", raw)
	}
}

// A custom provider NOT declared with reasoning_split is forwarded exactly as
// sent — no flag added to a backend that may not know it.
func TestProxyDoesNotInjectForOtherProviders(t *testing.T) {
	up := miniMaxLike(t)
	srv, name := proxyEnv(t, up, ServerOptions{}) // declared without reasoning_split
	const plain = `{"model":"m","messages":[{"role":"user","content":"Say pong"}]}`
	do(t, "POST", proxyURL(srv, name, "/chat/completions"), plain, nil)
	if got := string(up.last(t).Body); got != plain {
		t.Errorf("body was altered for a provider that doesn't use reasoning_split:\n got %s\nwant %s", got, plain)
	}
}

// MiniMax itself: the real provider, redirected at the backend double.
func TestProxyMiniMaxInjectsReasoningSplit(t *testing.T) {
	up := miniMaxLike(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MINIMAX_API_KEY", "")
	t.Cleanup(config.SwapStoresForTest(configstore.NewInMemoryStore(), configstore.NewInMemoryStore()))
	if err := config.GetCredentialsManager().SetCredential("minimax", config.ProviderCredential{Type: "api_key", APIKey: "mm-key"}); err != nil {
		t.Fatal(err)
	}
	mm := providers.NewMiniMax()
	providers.RedirectForTest(mm, up.URL)
	t.Cleanup(providers.SetForTest([]providers.Provider{mm}))
	a := agent.New(agent.AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil()})
	t.Cleanup(func() { a.Close() })
	srv, err := Start(a, "", ServerOptions{Logger: logx.NewNilLogger(), KeepAgentOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	resp, body := do(t, "POST", "http://"+srv.Addr()+"/api/providers/minimax/proxy/chat/completions",
		`{"model":"MiniMax-M3","max_tokens":50,"stream":false,"messages":[{"role":"user","content":"Say pong"}]}`, nil)
	if resp.StatusCode != 200 || strings.Contains(string(body), "<think>") || !strings.Contains(string(body), `"content":"pong"`) {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if up.last(t).Header.Get("Authorization") != "Bearer mm-key" {
		t.Errorf("auth = %q", up.last(t).Header.Get("Authorization"))
	}
	// GET /models goes through unchanged
	do(t, "GET", "http://"+srv.Addr()+"/api/providers/minimax/proxy/models", "", nil)
	if got := up.last(t); got.Method != "GET" || len(got.Body) != 0 {
		t.Errorf("GET /models was altered: %+v", got)
	}
}

// ── models.retrieve(): GET /models/<id> ──────────────────────────────────

// An official SDK's models.retrieve() asks for ONE model by id. The id may hold
// a colon ("gemma3:4b") or — percent-encoded by every SDK — a slash
// ("org/model"); both must reach the provider exactly as the SDK wrote them.
func TestProxyForwardsModelRetrieveWithAwkwardIDs(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"x","object":"model"}`)
	})
	srv, name := proxyEnv(t, up, ServerOptions{})
	for _, tc := range []struct{ sent, wantRaw string }{
		{"/models/gpt-4o", "/models/gpt-4o"},
		{"/models/gemma3:4b", "/models/gemma3:4b"},
		{"/models/deepseek-v4.1-flash:1017", "/models/deepseek-v4.1-flash:1017"},
		{"/models/org%2Fmodel-x", "/models/org%2Fmodel-x"},
		{"/models/org%2Fmodel-x:7b", "/models/org%2Fmodel-x:7b"},
		{"/models/a%20b", "/models/a%20b"},
	} {
		resp, b := do(t, "GET", proxyURL(srv, name, tc.sent), "", nil)
		if resp.StatusCode != 200 {
			t.Errorf("%s: %d %s", tc.sent, resp.StatusCode, b)
			continue
		}
		got := up.last(t)
		if got.Method != "GET" || got.RawPath != tc.wantRaw {
			t.Errorf("%s: upstream saw %s %s, want %s", tc.sent, got.Method, got.RawPath, tc.wantRaw)
		}
	}
}

// The retrieve route must not become a way around the allowlist.
func TestProxyModelRetrieveStaysConfined(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) { w.Write([]byte(`{}`)) })
	srv, name := proxyEnv(t, up, ServerOptions{})
	n0 := up.count()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/models/a/b", 403},       // two real segments: not a model id
		{"GET", "/models/", 403},          // empty id
		{"DELETE", "/models/gpt-4o", 403}, // a model is read-only here
		{"POST", "/models/gpt-4o", 403},
		{"PUT", "/models/gpt-4o", 403},
		{"GET", "/models/..%2Fadmin", 400}, // a dot part inside the id
		{"GET", "/models/%2e%2e%2fadmin", 400},
		{"GET", "/models/a%2F%2Fb", 400},      // empty part
		{"GET", "/chat%2Fcompletions", 400},   // an encoded slash outside a model id
		{"GET", "/other/org%2Fmodel", 400},    // ...or under any other prefix
		{"GET", "/models/x/org%2Fmodel", 400}, // ...or not the last segment of /models/<id>
	} {
		req, _ := http.NewRequest(tc.method, proxyURL(srv, name, tc.path), nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
	if up.count() != n0 {
		t.Error("a rejected models request still reached the upstream")
	}
}

// Every provider's allowlist covers retrieve — and ONLY a single-segment id.
func TestEveryProviderAllowsModelRetrieve(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, p := range providers.All() {
		up, err := p.Upstream()
		if err != nil || up.Allowed == nil {
			continue // not connected here: the allowlist is the same code regardless
		}
		models := "/models"
		if p.Dialect() == providers.DialectAnthropic || p.Name() == "ollama" {
			models = "/v1/models"
		}
		if !up.Allowed("GET", models+"/some-id") {
			t.Errorf("%s: GET %s/<id> not allowed", p.Name(), models)
		}
		if up.Allowed("GET", models+"/a/b") || up.Allowed("DELETE", models+"/some-id") {
			t.Errorf("%s: retrieve allowlist too wide", p.Name())
		}
	}
}

// The server's secret authenticates the caller TO harness: it must never reach
// the provider, whichever header it came in.
func TestTheServerSecretNeverReachesTheProvider(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(200)
		w.Write([]byte(`{}`))
	})
	const sec = "hs_must-not-leak"
	srv, name := proxyEnv(t, up, ServerOptions{Secret: sec})
	for hdr, val := range map[string]string{"X-Harness-Sec": sec, "Authorization": "Bearer " + sec} {
		resp, _ := do(t, "POST", proxyURL(srv, name, "/chat/completions"), `{}`, map[string]string{"Content-Type": "application/json", hdr: val})
		if resp.StatusCode != 200 {
			t.Fatalf("via %s: status %d", hdr, resp.StatusCode)
		}
		got := up.last(t)
		for k, vs := range got.Header {
			for _, v := range vs {
				if strings.Contains(v, sec) {
					t.Errorf("the secret (sent as %s) reached the provider in %s: %q", hdr, k, v)
				}
			}
		}
		if got.Header.Get("X-Harness-Sec") != "" {
			t.Errorf("X-Harness-Sec reached the provider (sent as %s)", hdr)
		}
	}
}

// codexCatalog is the shape codex's /models answered live (trimmed): two
// listed models, hidden ones that are callable but not offered.
const codexCatalog = `{"models":[
{"slug":"gpt-reserve","display_name":"r","visibility":"hide","priority":1,"context_window":272000},
{"slug":"gpt-5.6-luna","display_name":"Luna","visibility":"list","priority":10,"context_window":272000,"supported_reasoning_levels":[{"effort":"low"}]},
{"slug":"gpt-5.6-terra","display_name":"Terra","visibility":"list","priority":20,"context_window":272000},
{"slug":"codex-auto-review","display_name":"x","visibility":"hide","priority":5}]}`

// Through the proxy, codex's /models speaks the standard OpenAI shape (what
// every client and SDK reads): the client_version Codex demands is added, and
// only the listed models come back, in Codex's priority order. GET /models/:id
// answers one listed model, 404 for a hidden or unknown one.
func TestProxyCodexModelsSpeakTheStandardShape(t *testing.T) {
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Query().Get("client_version") == "" {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"client_version required"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, codexCatalog)
	})
	srv := nativeServer(t, up, map[string]config.ProviderCredential{
		"codex-oauth": {Type: "oauth", AccessToken: "CODEX-TOKEN", RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()},
	})
	base := "http://" + srv.Addr() + "/api/providers/codex-oauth/proxy"
	resp, got := do(t, "GET", base+"/models", "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, got)
	}
	var list struct {
		Object string `json:"object"`
		Data   []struct {
			ID, Object, OwnedBy string
		} `json:"data"`
	}
	if err := json.Unmarshal(got, &list); err != nil {
		t.Fatalf("not JSON: %s", got)
	}
	var ids []string
	for _, d := range list.Data {
		ids = append(ids, d.ID)
	}
	if list.Object != "list" || strings.Join(ids, ",") != "gpt-5.6-terra,gpt-5.6-luna" {
		t.Errorf("list = %s", got)
	}
	if !strings.Contains(string(got), `"object":"model"`) || strings.Contains(string(got), "slug") {
		t.Errorf("not the standard shape: %s", got)
	}
	if q := up.last(t).Query; !strings.Contains(q, "client_version=") {
		t.Errorf("client_version not added: %q", q)
	}
	resp, got = do(t, "GET", base+"/models/gpt-5.6-luna", "", nil)
	if resp.StatusCode != 200 || !strings.Contains(string(got), `"id":"gpt-5.6-luna"`) || strings.Contains(string(got), `"data"`) {
		t.Errorf("retrieve = %d %s", resp.StatusCode, got)
	}
	for _, id := range []string{"gpt-reserve", "nope"} {
		if resp, got := do(t, "GET", base+"/models/"+id, "", nil); resp.StatusCode != 404 {
			t.Errorf("retrieve %s = %d %s, want 404", id, resp.StatusCode, got)
		}
	}
	// only GET is answered locally: anything else is the allowlist's business
	if resp, _ := do(t, "POST", base+"/models", "{}", nil); resp.StatusCode != 403 {
		t.Errorf("POST /models = %d, want 403 (not allowed)", resp.StatusCode)
	}
}

// The motivating case end to end: instance A serves codex-oauth; instance B
// declares a custom openai-responses provider at A's proxy root and uses it
// with no credential: B lists A's models (the standard shape) and runs a turn,
// and A adds the Codex identity once (B's own request carries none).
func TestCustomResponsesSharesCodexThroughTheProxy(t *testing.T) {
	stream := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"from A\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n"
	up := newFakeUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, codexCatalog)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, stream)
	})
	a := nativeServer(t, up, map[string]config.ProviderCredential{
		"codex-oauth": {Type: "oauth", AccessToken: "CODEX-TOKEN", RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), AccountID: "acct-9"},
	})
	name := fmt.Sprintf("shared-codex-%d", proxySeq.Add(1))
	if err := admin.RegisterResponses(name, "http://"+a.Addr()+"/api/providers/codex-oauth/proxy"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider(name) })
	b := providers.Find(name)
	metas, err := b.FetchModels()
	if err != nil || len(metas) != 2 {
		t.Fatalf("B's models through A = %v, %v", metas, err)
	}
	resp, err := b.CompleteStream(context.Background(), &types.Request{Model: "gpt-5.6-luna", ThinkingLevel: "high",
		Messages: []types.Message{types.NewUserTextMessage("hi")}}, nil)
	if err != nil || resp.Text != "from A" {
		t.Fatalf("turn = %+v, %v", resp, err)
	}
	seen := up.last(t)
	if seen.Path != "/backend-api/codex/responses" || seen.Header.Get("Authorization") != "Bearer CODEX-TOKEN" || seen.Header.Get("Chatgpt-Account-Id") != "acct-9" || !strings.HasPrefix(seen.Header.Get("User-Agent"), "codex_cli_rs/") {
		t.Errorf("A forwarded %s with %v", seen.Path, seen.Header)
	}
	if !strings.Contains(string(seen.Body), `"effort":"high"`) {
		t.Errorf("body = %s", seen.Body)
	}
}
