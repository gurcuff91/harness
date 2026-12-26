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
	"time"

	"github.com/gurcuff91/harness/configstore"
	"github.com/gurcuff91/harness/internal/config"
	"github.com/gurcuff91/harness/types"
)

// metaOAuthFake answers like api.meta.ai did live for a Muse Code
// subscription: /muse-code/key mints (with the access token) the api key and
// the usage; /muse-code/models and /v1/responses take the api key.
type metaOAuthFake struct {
	*httptest.Server
	mu       sync.Mutex
	mints    int
	keyValid bool // a 401 on /v1/responses while false
	revoked  bool // the access token is refused by the mint
	noUsage  bool // the mint omits subs_usage (measured: no use yet in a new 5-hour window)
	mintHdrs []http.Header
	respHdrs []http.Header
	respBody []string
	mintKey  string
}

func newMetaOAuthFake(t *testing.T) *metaOAuthFake {
	t.Helper()
	catalog, err := os.ReadFile(filepath.Join("testdata", "meta_oauth_models.json"))
	if err != nil {
		t.Fatal(err)
	}
	stream, err := os.ReadFile(filepath.Join("testdata", "responses", "stream_meta_tool_call.sse"))
	if err != nil {
		t.Fatal(err)
	}
	f := &metaOAuthFake{keyValid: true, mintKey: "LLM_minted_1"}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		auth := r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/muse-code/key":
			f.mintHdrs = append(f.mintHdrs, r.Header.Clone())
			if auth != "Bearer ACCESS" || f.revoked {
				w.WriteHeader(401)
				io.WriteString(w, `{"title":"Authentication Error","detail":"Authentication Error","status":401}`)
				return
			}
			f.mints++
			usage := `,"subs_usage":{"window":{"used_percent":7,"window_duration_mins":300,"resets_at":1798317689},"weekly":{"used_percent":2,"resets_at":1798416000},"tier":"1"}`
			if f.noUsage {
				usage = ""
			}
			io.WriteString(w, `{"api_key":"`+f.mintKey+`","base_url":"`+f.URL+`/v1","has_payment_method":true,"require_payment":false,"is_subs_active":true,"subs_tier_name":"Muse Code Everyday Usage"`+usage+`}`)
		case "/muse-code/models":
			if auth != "Bearer "+f.mintKey {
				w.WriteHeader(401)
				return
			}
			w.Write(catalog)
		case "/v1/responses":
			f.respHdrs = append(f.respHdrs, r.Header.Clone())
			b, _ := io.ReadAll(r.Body)
			f.respBody = append(f.respBody, string(b))
			if auth != "Bearer "+f.mintKey || !f.keyValid {
				w.WriteHeader(401)
				io.WriteString(w, `{"error":{"code":"invalid_api_key","message":"Unauthorized","type":"authentication_error"}}`)
				f.keyValid = true // the next mint gives a working key
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write(stream)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func metaOAuthFor(t *testing.T, f *metaOAuthFake) *MetaOAuth {
	t.Helper()
	t.Cleanup(config.SwapStoresForTest(configstore.NewInMemoryStore(), configstore.NewInMemoryStore()))
	m := NewMetaOAuth()
	m.apiBase = f.URL
	return m
}

// Connecting validates the token by minting; the access token is stored, the
// minted key is NOT (memory only).
func TestMetaOAuthConnect(t *testing.T) {
	f := newMetaOAuthFake(t)
	m := metaOAuthFor(t, f)
	if err := m.Connect(types.OAuthCredentials("BAD", "", 0, "")); err == nil {
		t.Fatal("a refused token connected")
	}
	if m.IsActive() {
		t.Fatal("a refused token left it active")
	}
	if err := m.Connect(types.OAuthCredentials("ACCESS", "", 0, "")); err != nil {
		t.Fatal(err)
	}
	c, found, _ := config.GetCredentialsManager().OAuth("meta-oauth")
	if !found || c.AccessToken != "ACCESS" {
		t.Fatalf("stored = %+v found=%v", c, found)
	}
	raw, _ := json.Marshal(c)
	if strings.Contains(string(raw), "LLM_minted") {
		t.Errorf("the minted key was stored: %s", raw)
	}
	// Muse's identity on the mint: its UA and x-api-version
	h := f.mintHdrs[len(f.mintHdrs)-1]
	if h.Get("X-Api-Version") != "1.0.0" || !strings.HasPrefix(h.Get("User-Agent"), "muse-build/") {
		t.Errorf("mint headers = %v", h)
	}
}

// Only the -contributor chat models are offered (the subscription's), with
// the catalog's limits and levels, as subscription models (no per-token price).
func TestMetaOAuthModelsAreTheContributorOnes(t *testing.T) {
	f := newMetaOAuthFake(t)
	m := metaOAuthFor(t, f)
	if err := m.Connect(types.OAuthCredentials("ACCESS", "", 0, "")); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, x := range m.Models() {
		ids = append(ids, x.ID)
		if !x.IsSubscription || x.ContextWindow != 1007997 || x.MaxTokens != 128000 || !x.Vision || !x.Thinking {
			t.Errorf("%s: %+v", x.ID, x)
		}
		if x.Sources[types.FieldContextWindow] != types.SourceProvider {
			t.Errorf("%s: sources = %v", x.ID, x.Sources)
		}
		// The per-token prices of the same model on Meta Model API (meta's
		// table): what the usage WOULD cost — the footer shows it with
		// "(sub)", as claude-oauth and codex-oauth do. Never charged.
		base := metaModelMeta(strings.TrimSuffix(x.ID, "-contributor"))
		if x.InputPrice != base.InputPrice || x.OutputPrice != base.OutputPrice || x.CacheRead != base.CacheRead || x.InputPrice == 0 || x.Sources[types.FieldPricing] != types.SourceRegistry {
			t.Errorf("%s: prices %v/%v/%v (src %s), want meta's %v/%v/%v", x.ID, x.InputPrice, x.OutputPrice, x.CacheRead, x.Sources[types.FieldPricing], base.InputPrice, base.OutputPrice, base.CacheRead)
		}
	}
	sort.Strings(ids)
	if got := strings.Join(ids, ","); got != "muse-spark-1.2-contributor,muse-spark-1.3-contributor,muse-wonder-1.0-contributor" {
		t.Errorf("models = %s", got)
	}
	if !m.ModelMeta("muse-spark-1.3-contributor").EffortLevels["max"] || m.ModelMeta("muse-spark-1.2-contributor").EffortLevels["max"] {
		t.Error("max must follow the catalog's variants")
	}
}

// The chat goes to /v1/responses with the MINTED key and nothing of Muse; a
// 401 there re-mints once and retries.
func TestMetaOAuthChatAndRemint(t *testing.T) {
	f := newMetaOAuthFake(t)
	m := metaOAuthFor(t, f)
	if err := m.Connect(types.OAuthCredentials("ACCESS", "", 0, "")); err != nil {
		t.Fatal(err)
	}
	req := &types.Request{Model: "muse-spark-1.3-contributor", ThinkingLevel: "max", SafetyIdentifier: "u-1", Messages: []types.Message{types.NewUserTextMessage("hi")}}
	resp, err := m.CompleteStream(context.Background(), req, nil)
	if err != nil || len(resp.ToolCalls) != 1 {
		t.Fatalf("resp = %+v, %v", resp, err)
	}
	h := f.respHdrs[0]
	if h.Get("Authorization") != "Bearer LLM_minted_1" || h.Get("X-Api-Version") != "" || strings.Contains(h.Get("User-Agent"), "muse") {
		t.Errorf("chat headers = %v", h)
	}
	var b map[string]any
	json.Unmarshal([]byte(f.respBody[0]), &b)
	if r, _ := b["reasoning"].(map[string]any); r["effort"] != "max" || r["summary"] != "auto" || b["safety_identifier"] != "u-1" {
		t.Errorf("body = %s", f.respBody[0])
	}
	// the key goes stale: one 401, a re-mint, the turn succeeds
	f.mu.Lock()
	f.keyValid, f.mintKey = false, "LLM_minted_2"
	mintsBefore := f.mints
	f.mu.Unlock()
	if _, err := m.CompleteStream(context.Background(), req, nil); err != nil {
		t.Fatalf("after a stale key: %v", err)
	}
	if f.mints != mintsBefore+1 {
		t.Errorf("mints = %d, want one re-mint", f.mints-mintsBefore)
	}
}

// A revoked login: the mint refuses the token → an error that says to
// connect again.
func TestMetaOAuthRevokedLoginSaysReconnect(t *testing.T) {
	f := newMetaOAuthFake(t)
	m := metaOAuthFor(t, f)
	if err := m.Connect(types.OAuthCredentials("ACCESS", "", 0, "")); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.revoked, f.keyValid = true, false
	f.mu.Unlock()
	_, err := m.CompleteStream(context.Background(), &types.Request{Model: "muse-spark-1.3-contributor", Messages: []types.Message{types.NewUserTextMessage("hi")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "harness connect meta-oauth") {
		t.Errorf("err = %v", err)
	}
}

// The quota is the mint's subs_usage: the 5-hour window and the weekly one,
// with the plan.
func TestMetaOAuthQuota(t *testing.T) {
	f := newMetaOAuthFake(t)
	m := metaOAuthFor(t, f)
	if _, err := m.Quota(context.Background()); !errors.Is(err, ErrNoUpstream) {
		t.Errorf("not connected: %v", err)
	}
	if err := m.Connect(types.OAuthCredentials("ACCESS", "", 0, "")); err != nil {
		t.Fatal(err)
	}
	q, err := m.Quota(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if q.Provider != "meta-oauth" || q.Plan != "Muse Code Everyday Usage" || len(q.Windows) != 2 {
		t.Fatalf("quota = %+v", q)
	}
	s, w := q.Windows[0], q.Windows[1]
	if s.Name != "session" || s.UsedPercent != 7 || !s.ResetsAt.Equal(time.Unix(1798317689, 0).UTC()) {
		t.Errorf("session = %+v", s)
	}
	if w.Name != "weekly" || w.UsedPercent != 2 || !w.ResetsAt.Equal(time.Unix(1798416000, 0).UTC()) {
		t.Errorf("weekly = %+v", w)
	}
}

// It shares the subscription through its proxy: the minted key, the
// Responses allowlist.
func TestMetaOAuthUpstream(t *testing.T) {
	f := newMetaOAuthFake(t)
	m := metaOAuthFor(t, f)
	if _, err := m.Upstream(); err == nil {
		t.Fatal("not connected must be ErrNoUpstream")
	}
	if err := m.Connect(types.OAuthCredentials("ACCESS", "", 0, "")); err != nil {
		t.Fatal(err)
	}
	up, err := m.Upstream()
	if err != nil || up.BaseURL != f.URL+"/v1" || up.Headers["Authorization"] != "Bearer LLM_minted_1" || !up.Allowed("POST", "/responses") {
		t.Fatalf("upstream = %+v, %v", up, err)
	}
	if m.Dialect() != DialectOpenAIResponses || m.CredentialType() != types.CredTypeOAuth {
		t.Errorf("dialect/cred = %s/%s", m.Dialect(), m.CredentialType())
	}
}

// A hidden -contributor model, or one without tools or text output, is not
// offered.
func TestMetaOAuthFiltersHiddenAndNonChat(t *testing.T) {
	body := []byte(`{"data":[
{"id":"a-contributor","metadata":{"muse-code":{"is_hidden":true,"tool_call":true,"modalities":{"input":["text"],"output":["text"]}}}},
{"id":"b-contributor","metadata":{"muse-code":{"is_hidden":false,"tool_call":false,"modalities":{"input":["text"],"output":["text"]}}}},
{"id":"c-contributor","metadata":{"muse-code":{"is_hidden":false,"tool_call":true,"modalities":{"input":["text"],"output":["image"]}}}},
{"id":"d-contributor","metadata":{"muse-code":{"is_hidden":false,"tool_call":true,"modalities":{"input":["text"],"output":["text"]}}}},
{"id":"e-contributor"}]}`)
	metas, err := metaOAuthModels(body)
	if err != nil || len(metas) != 1 || metas[0].ID != "d-contributor" {
		t.Errorf("models = %+v, %v", metas, err)
	}
}

// An account without an active subscription does not connect, and says why.
func TestMetaOAuthNoSubscription(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"api_key":"LLM_x","base_url":"x","is_subs_active":false,"action_url":"https://accountscenter.meta.com/muse_code/"}`)
	}))
	defer srv.Close()
	t.Cleanup(config.SwapStoresForTest(configstore.NewInMemoryStore(), configstore.NewInMemoryStore()))
	m := NewMetaOAuth()
	m.apiBase = srv.URL
	err := m.Connect(types.OAuthCredentials("ACCESS", "", 0, ""))
	if err == nil || !strings.Contains(err.Error(), "no active Muse Code subscription") || !strings.Contains(err.Error(), "accountscenter") {
		t.Errorf("err = %v", err)
	}
}

// Measured (2026-12-26): once the 5-hour window has expired and nothing was
// used in the new one, Meta's mint omits subs_usage ENTIRELY — the weekly
// window included — and Muse Code itself says "No usage data
// (server_sent_no_usage)". The quota says so (Note) instead of an
// unexplained empty list; the weekly window of an earlier reading of this
// process, not yet reset, is kept and marked stale; the 5-hour one is not
// invented.
func TestMetaOAuthQuotaWithoutUsage(t *testing.T) {
	f := newMetaOAuthFake(t)
	m := metaOAuthFor(t, f)
	if err := m.Connect(types.OAuthCredentials("ACCESS", "", 0, "")); err != nil {
		t.Fatal(err)
	}
	// no earlier reading: no window, but a note that says why
	f.mu.Lock()
	f.noUsage = true
	f.mu.Unlock()
	q, err := m.Quota(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Windows) != 0 || q.Plan != "Muse Code Everyday Usage" || !strings.Contains(q.Note, "no usage") {
		t.Fatalf("quota = %+v", q)
	}

	// an earlier reading with a weekly window that has not reset yet
	f.mu.Lock()
	f.noUsage = false
	f.mu.Unlock()
	m.now = func() time.Time { return time.Unix(1798300000, 0) }
	if _, err := m.Quota(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.noUsage = true
	f.mu.Unlock()
	q, err = m.Quota(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Windows) != 1 || q.Windows[0].Name != "weekly" || q.Windows[0].UsedPercent != 2 || !q.Windows[0].Stale || q.Note == "" {
		t.Fatalf("quota = %+v", q)
	}
	// once that weekly window has reset, it is not served any more
	m.now = func() time.Time { return time.Unix(1798416001, 0) }
	q, _ = m.Quota(context.Background())
	if len(q.Windows) != 0 {
		t.Errorf("a reset weekly window was served: %+v", q.Windows)
	}
}

// The mint answer's keys are logged at debug when there is no usage — never
// the api key or any value.
func TestMetaOAuthNoUsageKeysAreSafeToLog(t *testing.T) {
	keys := mintKeys([]byte(`{"api_key":"LLM_secret","subs_tier_name":"x","user_email":"a@b"}`))
	if strings.Join(keys, ",") != "api_key,subs_tier_name,user_email" {
		t.Errorf("keys = %v", keys)
	}
	for _, k := range keys {
		if strings.Contains(k, "LLM_secret") || strings.Contains(k, "a@b") {
			t.Errorf("a value leaked: %v", keys)
		}
	}
}

// The no-usage diagnostic reports the answer's KEYS, once per process.
func TestMetaOAuthNoUsageHookOnceWithKeysOnly(t *testing.T) {
	var calls [][]string
	MetaOAuthNoUsageHook = func(k []string) { calls = append(calls, k) }
	metaNoUsageOnce = sync.Once{}
	t.Cleanup(func() { MetaOAuthNoUsageHook = nil; metaNoUsageOnce = sync.Once{} })
	f := newMetaOAuthFake(t)
	m := metaOAuthFor(t, f)
	f.noUsage = true
	if err := m.Connect(types.OAuthCredentials("ACCESS", "", 0, "")); err != nil {
		t.Fatal(err)
	}
	m.Quota(context.Background())
	m.Quota(context.Background())
	if len(calls) != 1 {
		t.Fatalf("hook called %d times, want once", len(calls))
	}
	got := strings.Join(calls[0], ",")
	if !strings.Contains(got, "subs_tier_name") || strings.Contains(got, "subs_usage") || strings.Contains(got, "LLM_minted") {
		t.Errorf("keys = %s", got)
	}
}
