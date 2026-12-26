package providers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/gurcuff91/harness/configstore"
	"github.com/gurcuff91/harness/internal/config"
	llm "github.com/gurcuff91/harness/internal/providers/llm"
	"github.com/gurcuff91/harness/types"
)

// metaModelsJSON is what GET /v1/models ANSWERED live (2026-12-26): 12 ids, no
// capabilities, created 0. Six are chat models; the rest generate images,
// video or speech, or segment images.
const metaModelsJSON = `{"object":"list","data":[
{"id":"muse-image-2.0","object":"model","created":0,"owned_by":"meta"},
{"id":"muse-video-2.0","object":"model","created":0,"owned_by":"meta"},
{"id":"muse-realtime-voice-1.0","object":"model","created":0,"owned_by":"meta"},
{"id":"muse-ember-1.1","object":"model","created":0,"owned_by":"meta"},
{"id":"muse-ember-1.0","object":"model","created":0,"owned_by":"meta"},
{"id":"muse-wonder-1.0","object":"model","created":0,"owned_by":"meta"},
{"id":"sam-3.1","object":"model","created":0,"owned_by":"meta"},
{"id":"muse-voice-transcribe-1.0","object":"model","created":0,"owned_by":"meta"},
{"id":"muse-spark-1.3","object":"model","created":0,"owned_by":"meta"},
{"id":"muse-image-1.0","object":"model","created":0,"owned_by":"meta"},
{"id":"muse-spark-1.2","object":"model","created":0,"owned_by":"meta"},
{"id":"muse-spark-1.1","object":"model","created":0,"owned_by":"meta"}]}`

// metaFake is a fake api.meta.ai: /v1/models answers with the real list for
// the good key and the real 401 otherwise; /v1/responses records the body and
// answers with a captured stream.
type metaFake struct {
	*httptest.Server
	mu      sync.Mutex
	bodies  []string
	headers []http.Header
	models  string
}

const metaGoodKey = "LLM_1_good"

func newMetaFake(t *testing.T) *metaFake {
	t.Helper()
	f := &metaFake{models: metaModelsJSON}
	stream, err := os.ReadFile(filepath.Join("testdata", "responses", "stream_meta_tool_call.sse"))
	if err != nil {
		t.Fatal(err)
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+metaGoodKey {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":{"code":"invalid_api_key","message":"Unauthorized","param":null,"type":"authentication_error"}}`)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			io.WriteString(w, f.models)
		case "/v1/responses":
			b, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.bodies = append(f.bodies, string(b))
			f.headers = append(f.headers, r.Header.Clone())
			f.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write(stream)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func metaFor(t *testing.T, f *metaFake) *Meta {
	t.Helper()
	t.Cleanup(config.SwapStoresForTest(configstore.NewInMemoryStore(), configstore.NewInMemoryStore()))
	t.Setenv(metaAPIKeyEnv, "")
	m := NewMeta()
	m.baseURL = f.URL + "/v1"
	return m
}

func TestMetaConnectValidatesTheKeyWithTheModelList(t *testing.T) {
	f := newMetaFake(t)
	m := metaFor(t, f)
	if err := m.Connect(types.APIKeyCredentials("LLM_1_bad")); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("a rejected key connected: %v", err)
	}
	if m.IsActive() {
		t.Fatal("a rejected key left the provider active")
	}
	if _, found, _ := config.GetCredentialsManager().APIKey("meta"); found {
		t.Fatal("a rejected key was stored")
	}
	if err := m.Connect(types.APIKeyCredentials(metaGoodKey)); err != nil {
		t.Fatal(err)
	}
	if k, found, _ := config.GetCredentialsManager().APIKey("meta"); !found || k != metaGoodKey {
		t.Fatalf("stored key = %q found=%v", k, found)
	}
	if !m.IsActive() || len(m.Models()) != 6 {
		t.Fatalf("active=%v models=%d, want active with 6", m.IsActive(), len(m.Models()))
	}
}

// The env var is the provider-prefixed one (owner's decision), never Meta's
// own MODEL_API_KEY.
func TestMetaReadsMETA_MODEL_API_KEY(t *testing.T) {
	f := newMetaFake(t)
	m := metaFor(t, f)
	if metaAPIKeyEnv != "META_MODEL_API_KEY" {
		t.Fatalf("env var = %q", metaAPIKeyEnv)
	}
	t.Setenv("MODEL_API_KEY", metaGoodKey)
	if m.IsActive() {
		t.Fatal("MODEL_API_KEY must not activate the provider")
	}
	t.Setenv("META_MODEL_API_KEY", metaGoodKey)
	if !m.IsActive() {
		t.Fatal("META_MODEL_API_KEY did not activate the provider")
	}
}

// Only the chat models are offered, by prefix, so a new version appears by
// itself and image, video, voice and SAM never do.
func TestMetaOffersOnlyTheChatModels(t *testing.T) {
	f := newMetaFake(t)
	m := metaFor(t, f)
	t.Setenv(metaAPIKeyEnv, metaGoodKey)
	metas, err := m.FetchModels()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, x := range metas {
		ids = append(ids, x.ID)
	}
	got := strings.Join(sortedStrings(ids), ",")
	want := "muse-ember-1.0,muse-ember-1.1,muse-spark-1.1,muse-spark-1.2,muse-spark-1.3,muse-wonder-1.0"
	if got != want {
		t.Errorf("models = %s\nwant     %s", got, want)
	}
}

// What the endpoint does not give comes from the table (source registry); an
// unknown id of a known family takes its family's row (source inferred).
func TestMetaModelTable(t *testing.T) {
	cases := map[string]struct {
		ctx, out        int
		in, outP, cache float64
		max             bool
		src             string
	}{
		"muse-wonder-1.0": {1048576, 131072, 4.00, 20.00, 0.20, true, types.SourceRegistry},
		"muse-spark-1.3":  {1048576, 131072, 1.25, 4.25, 0.15, true, types.SourceRegistry},
		"muse-spark-1.2":  {1048576, 131072, 1.25, 4.25, 0.15, false, types.SourceRegistry},
		"muse-spark-1.1":  {1048576, 131072, 1.25, 4.25, 0.15, false, types.SourceRegistry},
		"muse-ember-1.1":  {1048576, 524288, 0.07, 0.35, 0.002, true, types.SourceRegistry},
		"muse-ember-1.0":  {1048576, 524288, 0.10, 0.50, 0.004, true, types.SourceRegistry},
		"muse-spark-1.4":  {1048576, 131072, 1.25, 4.25, 0.15, true, types.SourceInferred},
		"muse-wonder-2.0": {1048576, 131072, 4.00, 20.00, 0.20, true, types.SourceInferred},
		"muse-ember-2.0":  {1048576, 524288, 0.07, 0.35, 0.002, true, types.SourceInferred},
	}
	for id, c := range cases {
		m := metaModelMeta(id)
		if m.ContextWindow != c.ctx || m.MaxTokens != c.out || m.InputPrice != c.in || m.OutputPrice != c.outP || m.CacheRead != c.cache || m.CacheWrite != 0 {
			t.Errorf("%s: %+v", id, m)
		}
		if !m.Vision || !m.Thinking || m.IsSubscription {
			t.Errorf("%s: vision/thinking must be true and pay-as-you-go: %+v", id, m)
		}
		if m.EffortLevels["max"] != c.max || !m.EffortLevels["xhigh"] || !m.EffortLevels["low"] {
			t.Errorf("%s: effort levels = %v, want max=%v", id, m.EffortLevels, c.max)
		}
		if m.Sources[types.FieldPricing] != c.src || m.Sources[types.FieldContextWindow] != c.src || m.Sources[types.FieldDisplayName] != types.SourceProvider {
			t.Errorf("%s: sources = %v, want %s", id, m.Sources, c.src)
		}
	}
}

// Thinking levels: always explicit (omitted, Wonder and Ember run at max);
// off → minimal (these models always reason); max only where the model takes
// it, else xhigh; a summary is always asked for.
func TestMetaReasoningLevels(t *testing.T) {
	for _, c := range []struct{ level, model, want string }{
		{"off", "muse-spark-1.3", "minimal"},
		{"", "muse-wonder-1.0", "minimal"},
		{"low", "muse-ember-1.1", "low"},
		{"medium", "muse-spark-1.2", "medium"},
		{"high", "muse-spark-1.3", "high"},
		{"xhigh", "muse-spark-1.1", "xhigh"},
		{"max", "muse-spark-1.3", "max"},
		{"max", "muse-wonder-1.0", "max"},
		{"max", "muse-ember-1.0", "max"},
		{"max", "muse-spark-1.2", "xhigh"},
		{"max", "muse-spark-1.1", "xhigh"},
		{"bogus", "muse-spark-1.3", "minimal"},
	} {
		r := metaReasoning(c.level, c.model)
		if r == nil || r.Effort != c.want || r.Summary != "auto" {
			t.Errorf("level %q on %s = %+v, want effort %q summary auto", c.level, c.model, r, c.want)
		}
	}
}

// End to end against the fake: the body is the shared dialect with Meta's
// options (effort always present, a summary asked for, no Codex identity),
// only the Bearer key goes out, and the captured stream comes back parsed.
func TestMetaCompleteStream(t *testing.T) {
	f := newMetaFake(t)
	m := metaFor(t, f)
	t.Setenv(metaAPIKeyEnv, metaGoodKey)
	resp, err := m.CompleteStream(context.Background(), &types.Request{
		Model: "muse-ember-1.1", SystemPrompt: "sys", ThinkingLevel: "off",
		Messages: []types.Message{types.NewUserTextMessage("hi")},
		Tools:    []types.ToolDef{{Name: "get_time", Description: "t", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "get_time" || resp.Text != "checking" {
		t.Errorf("resp = %+v", resp)
	}
	f.mu.Lock()
	body, h := f.bodies[0], f.headers[0]
	f.mu.Unlock()
	var b map[string]any
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		t.Fatal(err)
	}
	r, _ := b["reasoning"].(map[string]any)
	if r["effort"] != "minimal" || r["summary"] != "auto" || b["store"] != false || b["tool_choice"] != "auto" || b["instructions"] != "sys" {
		t.Errorf("body = %s", body)
	}
	if strings.Contains(body, "phase") || strings.Contains(body, "max_output_tokens") {
		t.Errorf("body carries a field Meta does not need: %s", body)
	}
	for _, k := range []string{"Originator", "Session-Id", "Chatgpt-Account-Id"} {
		if h.Get(k) != "" {
			t.Errorf("a Codex identity header was sent: %s", k)
		}
	}
	if !strings.HasPrefix(h.Get("User-Agent"), "Go-http-client") && strings.Contains(strings.ToLower(h.Get("User-Agent")), "codex") {
		t.Errorf("User-Agent = %q", h.Get("User-Agent"))
	}
}

// A non-200 is a ProviderAPIError named after meta, with Meta's message.
func TestMetaAPIErrorIsNamed(t *testing.T) {
	f := newMetaFake(t)
	m := metaFor(t, f)
	m.apiKey = "LLM_1_bad"
	_, err := m.CompleteStream(context.Background(), &types.Request{Model: "muse-ember-1.1", Messages: []types.Message{types.NewUserTextMessage("hi")}}, nil)
	var apiErr *types.ProviderAPIError
	if err == nil || !asProviderErr(err, &apiErr) || apiErr.Status != 401 || !strings.HasPrefix(apiErr.Message, "meta API error 401") {
		t.Fatalf("err = %v", err)
	}
}

func TestMetaUpstream(t *testing.T) {
	f := newMetaFake(t)
	m := metaFor(t, f)
	if _, err := m.Upstream(); err == nil {
		t.Fatal("no key must be ErrNoUpstream")
	}
	t.Setenv(metaAPIKeyEnv, metaGoodKey)
	up, err := m.Upstream()
	if err != nil {
		t.Fatal(err)
	}
	if up.BaseURL != f.URL+"/v1" || up.Headers["Authorization"] != "Bearer "+metaGoodKey || len(up.Headers) != 1 {
		t.Errorf("upstream = %+v", up)
	}
	for path, ok := range map[string]bool{"POST /responses": true, "POST /chat/completions": true, "GET /models": true, "GET /models/muse-spark-1.3": true, "POST /files": false, "DELETE /responses": false} {
		method, p, _ := strings.Cut(path, " ")
		if got := up.Allowed(method, p); got != ok {
			t.Errorf("%s allowed = %v, want %v", path, got, ok)
		}
	}
	if m.Dialect() != DialectOpenAIResponses {
		t.Errorf("dialect = %q", m.Dialect())
	}
}

// Meta is a built-in provider: registered, ordered and reserved.
func TestMetaIsRegistered(t *testing.T) {
	if !config.IsReservedProviderName("meta") {
		t.Error("meta is not a reserved provider name")
	}
	found := false
	for _, p := range All() {
		if p.Name() == "meta" {
			found = true
			if p.DisplayName() != "Meta Model API" {
				t.Errorf("display = %q", p.DisplayName())
			}
		}
	}
	if !found {
		t.Error("meta is not in the registry")
	}
}

var _ = llm.ResponsesReasoning{}

func sortedStrings(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

func asProviderErr(err error, target **types.ProviderAPIError) bool { return errors.As(err, target) }

// The safety identifier reaches the body of exactly the providers whose API
// has the field — meta, custom openai-responses and openai — and no other
// (codex-oauth's backend, Chat-Completions gateways that do not know it).
func TestSafetyIdentifierReachesOnlyItsProviders(t *testing.T) {
	req := func() *types.Request {
		return &types.Request{Model: "m", SafetyIdentifier: "u-42", Messages: []types.Message{types.NewUserTextMessage("hi")}}
	}
	// meta
	f := newMetaFake(t)
	m := metaFor(t, f)
	t.Setenv(metaAPIKeyEnv, metaGoodKey)
	if _, err := m.CompleteStream(context.Background(), req(), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.bodies[0], `"safety_identifier":"u-42"`) {
		t.Errorf("meta body = %s", f.bodies[0])
	}
	// custom openai-responses
	rf := newRespFake(t)
	if _, err := newCustomResponsesFor(rf).CompleteStream(context.Background(), req(), nil); err != nil {
		t.Fatal(err)
	}
	if b := rf.bodies[len(rf.bodies)-1]; !strings.Contains(b, `"safety_identifier":"u-42"`) {
		t.Errorf("custom responses body = %s", b)
	}
	// codex-oauth: the shared dialect with Codex's options never sends it
	cb, err := llm.ResponsesBody(codexResponsesRequest(req(), "s"))
	if err != nil || strings.Contains(string(cb), "safety_identifier") {
		t.Errorf("codex body = %s, %v", cb, err)
	}
	// none set: the field is absent everywhere
	plain := req()
	plain.SafetyIdentifier = ""
	if _, err := m.CompleteStream(context.Background(), plain, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.bodies[1], "safety_identifier") {
		t.Errorf("meta sent an empty safety_identifier: %s", f.bodies[1])
	}
}

// The built-in openai provider (whose Chat Completions API has the field)
// sends it.
func TestOpenAISendsTheSafetyIdentifier(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	o := &OpenAI{apiKey: "k", baseURL: srv.URL, client: srv.Client(), cache: map[string]types.ModelMeta{}}
	if _, err := o.CompleteStream(context.Background(), &types.Request{Model: "gpt-x", SafetyIdentifier: "u-42", Messages: []types.Message{types.NewUserTextMessage("hi")}}, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"safety_identifier":"u-42"`) {
		t.Errorf("body = %s", body)
	}
}
