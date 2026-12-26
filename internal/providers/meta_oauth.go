package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gurcuff91/harness/internal/config"
	"github.com/gurcuff91/harness/internal/oauthflow"
	llm "github.com/gurcuff91/harness/internal/providers/llm"
	"github.com/gurcuff91/harness/types"
)

// MetaOAuth serves a Muse Code SUBSCRIPTION (Meta Model API under a flat-fee
// plan) — the subscription twin of `meta` (pay-as-you-go), as claude-oauth is
// of anthropic. Design: docs/plans/2026-12-26-meta-oauth-design.md. MEASURED
// live against Muse Code 1.5.5 and the owner's account (2026-12-26):
//
//   - Login: the device-code grant (oauthflow/meta.go). It gives an access
//     token with NO refresh token and NO expiry.
//   - That token does not reach the API (/v1 answers 401 to it): it MINTS an
//     api key (POST /muse-code/key, Muse's x-api-version and User-Agent),
//     the same key for the same token, which also carries the plan and its
//     usage windows. The key is kept in memory only and minted again on a 401.
//   - Chat: /v1/responses with that key — the same API `meta` uses, with
//     nothing of Muse in the request. Only the "-contributor" models are
//     offered: they are what the subscription covers (the plain ids are
//     billed per token).
//   - The catalog with limits and effort levels: GET /muse-code/models.
//
// The owner accepted that this signs in as Muse Code (its public client id),
// whose credential Meta says is "for use with Muse Code only".
const (
	metaOAuthAPIBase = "https://api.meta.ai"
	// metaOAuthModelSuffix marks the models a subscription covers.
	metaOAuthModelSuffix = "-contributor"
	metaAPIVersion       = "1.0.0"
)

// ErrMetaLoginRevoked: the stored login no longer mints a key.
var ErrMetaLoginRevoked = errors.New("the Meta login is no longer valid: run 'harness connect meta-oauth' again")

// metaMint is the answer of POST /muse-code/key (the part harness reads).
type metaMint struct {
	APIKey         string `json:"api_key"`
	BaseURL        string `json:"base_url"`
	IsSubsActive   bool   `json:"is_subs_active"`
	RequirePayment bool   `json:"require_payment"`
	ActionURL      string `json:"action_url"`
	SubsTierName   string `json:"subs_tier_name"`
	SubsUsage      *struct {
		Window *struct {
			UsedPercent float64 `json:"used_percent"`
			Minutes     int     `json:"window_duration_mins"`
			ResetsAt    int64   `json:"resets_at"`
		} `json:"window"`
		Weekly *struct {
			UsedPercent float64 `json:"used_percent"`
			ResetsAt    int64   `json:"resets_at"`
		} `json:"weekly"`
	} `json:"subs_usage"`
}

// MetaOAuth implements Provider for a Muse Code subscription.
type MetaOAuth struct {
	client     *http.Client
	listClient *http.Client
	apiBase    string // a field so a test can point it at a fake

	credMu sync.Mutex
	token  string // the access token (from the store, or a Connect in progress)
	key    string // the minted api key (memory only)
	keyFor string // the token key was minted with
	base   string // the minted base_url ("<apiBase>/v1")

	cache map[string]types.ModelMeta
	mu    sync.RWMutex

	// lastWeekly is the weekly window of the last reading that had one: Meta
	// omits ALL of subs_usage between 5-hour windows (measured), so it is
	// served from here, marked stale, until it resets.
	quotaMu    sync.Mutex
	lastWeekly *types.QuotaWindow
	// now is the clock (tests replace it).
	now func() time.Time
}

// MetaOAuthNoUsageHook, when set, receives the top-level keys of a key-mint
// answer that carried no usage (never a value: the answer holds the minted
// api key) — ONCE per process, so a diagnostic does not repeat on every
// /info. nil = silent. Set by a caller that logs (harness serve).
var MetaOAuthNoUsageHook func(keys []string)

var metaNoUsageOnce sync.Once

// mintKeys lists the top-level keys of a JSON object, sorted — the only part
// of a mint answer that is safe to log.
func mintKeys(body []byte) []string {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return nil
	}
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func NewMetaOAuth() *MetaOAuth {
	return &MetaOAuth{
		client:     llm.NewProviderClient(0),
		listClient: llm.NewProviderClient(30 * time.Second),
		apiBase:    metaOAuthAPIBase,
		cache:      make(map[string]types.ModelMeta),
		now:        time.Now,
	}
}

func (m *MetaOAuth) Name() string                         { return "meta-oauth" }
func (m *MetaOAuth) DisplayName() string                  { return "Muse Code" }
func (m *MetaOAuth) Description() string                  { return describeState(m) }
func (m *MetaOAuth) CredentialType() types.CredentialType { return types.CredTypeOAuth }
func (m *MetaOAuth) Dialect() string                      { return DialectOpenAIResponses }

func (m *MetaOAuth) ActivationSource() ActivationSource {
	if _, err := m.ResolveCredentials(); err == nil {
		return ActivationCredentials
	}
	return ActivationNone
}

func (m *MetaOAuth) IsActive() bool {
	_, err := m.ResolveCredentials()
	return err == nil
}

// ResolveCredentials returns the stored login (the access token). A store
// that cannot be read keeps the last known token.
func (m *MetaOAuth) ResolveCredentials() (types.Credentials, error) {
	cred, ok, err := config.GetCredentialsManager().Credential("meta-oauth")
	m.credMu.Lock()
	defer m.credMu.Unlock()
	switch {
	case err != nil && m.token == "":
		return types.Credentials{}, fmt.Errorf("meta-oauth: could not read credentials: %w", err)
	case err == nil && ok && cred.AccessToken != "":
		if cred.AccessToken != m.token {
			m.token, m.key = cred.AccessToken, "" // another login: mint again
		}
	case err == nil && !ok && m.token != "" && m.keyFor == "":
		m.token = "" // disconnected elsewhere (a Connect in progress has keyFor set)
	}
	if m.token == "" {
		return types.Credentials{}, fmt.Errorf("meta-oauth: no credentials found")
	}
	return types.OAuthCredentials(m.token, "", 0, ""), nil
}

// Connect validates the login by minting a key, then stores the token.
func (m *MetaOAuth) Connect(creds types.Credentials) error {
	if creds.Type != types.CredTypeOAuth || creds.AccessToken == "" {
		return fmt.Errorf("meta-oauth expects oauth credentials with an access token")
	}
	m.credMu.Lock()
	m.token, m.key, m.keyFor = creds.AccessToken, "", creds.AccessToken
	m.credMu.Unlock()
	fail := func(err error) error {
		m.credMu.Lock()
		m.token, m.key, m.keyFor = "", "", ""
		m.credMu.Unlock()
		return fmt.Errorf("invalid credentials: %w", err)
	}
	if _, err := m.fetchModelsWith(creds.AccessToken); err != nil {
		return fail(err)
	}
	if err := config.GetCredentialsManager().SetCredential("meta-oauth", config.ProviderCredential{Type: "oauth", AccessToken: creds.AccessToken}); err != nil {
		return fail(err)
	}
	m.credMu.Lock()
	m.keyFor = ""
	m.credMu.Unlock()
	return nil
}

func (m *MetaOAuth) Disconnect() error {
	m.credMu.Lock()
	m.token, m.key, m.keyFor = "", "", ""
	m.credMu.Unlock()
	m.mu.Lock()
	m.cache = make(map[string]types.ModelMeta)
	m.mu.Unlock()
	return config.GetCredentialsManager().DeleteCredential("meta-oauth")
}

// mint asks for the api key (and the plan and its usage) with the access
// token, as Muse Code does. A 401 means the login is gone.
func (m *MetaOAuth) mint(ctx context.Context, token string) (*metaMint, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", m.apiBase+"/muse-code/key", bytes.NewReader([]byte(`{"onboard":false}`)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("x-api-version", metaAPIVersion)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", oauthflow.MetaUserAgent)
	resp, err := m.listClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("provider unreachable")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, ErrMetaLoginRevoked
	}
	if resp.StatusCode != http.StatusOK {
		return nil, types.NewProviderAPIError("meta-oauth", resp.StatusCode, body)
	}
	var mm metaMint
	if err := json.Unmarshal(body, &mm); err != nil || mm.APIKey == "" {
		return nil, fmt.Errorf("meta-oauth: the key answer has no api_key")
	}
	if mm.SubsUsage == nil && MetaOAuthNoUsageHook != nil {
		keys := mintKeys(body)
		metaNoUsageOnce.Do(func() { MetaOAuthNoUsageHook(keys) })
	}
	if !mm.IsSubsActive {
		msg := "meta-oauth: this Meta account has no active Muse Code subscription"
		if mm.ActionURL != "" {
			msg += " (" + mm.ActionURL + ")"
		}
		return nil, errors.New(msg)
	}
	return &mm, nil
}

// apiKey returns the minted key, minting it when there is none (or force).
func (m *MetaOAuth) apiKey(ctx context.Context, force bool) (key, base string, err error) {
	m.credMu.Lock()
	token, key, base := m.token, m.key, m.base
	m.credMu.Unlock()
	if token == "" {
		if _, err := m.ResolveCredentials(); err != nil {
			return "", "", err
		}
		m.credMu.Lock()
		token = m.token
		m.credMu.Unlock()
	}
	if key != "" && !force {
		return key, base, nil
	}
	mm, err := m.mint(ctx, token)
	if err != nil {
		return "", "", err
	}
	base = strings.TrimRight(mm.BaseURL, "/")
	if base == "" {
		base = m.apiBase + "/v1"
	}
	m.credMu.Lock()
	if m.token == token {
		m.key, m.base = mm.APIKey, base
	}
	m.credMu.Unlock()
	return mm.APIKey, base, nil
}

func (m *MetaOAuth) Models() []types.ModelMeta {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]types.ModelMeta, 0, len(m.cache))
	for _, x := range m.cache {
		out = append(out, x)
	}
	return out
}

func (m *MetaOAuth) ModelMeta(id string) *types.ModelMeta {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if x, ok := m.cache[id]; ok {
		return &x
	}
	return nil
}

func (m *MetaOAuth) FetchModels() ([]types.ModelMeta, error) {
	if _, err := m.ResolveCredentials(); err != nil {
		return nil, err
	}
	m.credMu.Lock()
	token := m.token
	m.credMu.Unlock()
	return m.fetchModelsWith(token)
}

// fetchModelsWith mints a key with token and lists the subscription's models.
func (m *MetaOAuth) fetchModelsWith(token string) ([]types.ModelMeta, error) {
	m.credMu.Lock()
	m.token = token
	m.credMu.Unlock()
	key, _, err := m.apiKey(context.Background(), true)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("GET", m.apiBase+"/muse-code/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", oauthflow.MetaUserAgent)
	resp, err := m.listClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("provider unreachable")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, types.NewProviderAPIError("meta-oauth", resp.StatusCode, body)
	}
	metas, err := metaOAuthModels(body)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.cache = make(map[string]types.ModelMeta, len(metas))
	for _, x := range metas {
		m.cache[x.ID] = x
	}
	m.mu.Unlock()
	return metas, nil
}

// metaOAuthModels keeps the subscription's chat models from /muse-code/models:
// a "-contributor" id, not hidden, with tools and text output. Limits and
// effort levels are the catalog's (source provider); prices are the plain
// model's on Meta Model API — what the usage would cost, never charged.
func metaOAuthModels(body []byte) ([]types.ModelMeta, error) {
	var list struct {
		Data []struct {
			ID       string `json:"id"`
			Metadata map[string]struct {
				Name       string `json:"name"`
				IsHidden   bool   `json:"is_hidden"`
				ToolCall   bool   `json:"tool_call"`
				Reasoning  bool   `json:"reasoning"`
				Modalities struct {
					Input  []string `json:"input"`
					Output []string `json:"output"`
				} `json:"modalities"`
				Limit struct {
					Context int `json:"context"`
					Output  int `json:"output"`
				} `json:"limit"`
				Variants map[string]json.RawMessage `json:"variants"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("failed to parse models response")
	}
	var out []types.ModelMeta
	for _, d := range list.Data {
		md, ok := d.Metadata["muse-code"]
		if !ok || !strings.HasSuffix(d.ID, metaOAuthModelSuffix) || md.IsHidden || !md.ToolCall || !contains(md.Modalities.Output, "text") {
			continue
		}
		levels := map[string]bool{}
		for _, l := range []string{"low", "medium", "high", "xhigh", "max"} {
			_, levels[l] = md.Variants[l]
		}
		name := md.Name
		if name == "" {
			name = d.ID
		}
		// Prices: the per-token prices of the same model on Meta Model API
		// (meta's table), so a session shows what the usage WOULD cost, marked
		// "(sub)" — what claude-oauth and codex-oauth do with their real
		// prices. The subscription charges nothing per token.
		base := metaModelMeta(strings.TrimSuffix(d.ID, metaOAuthModelSuffix))
		out = append(out, types.ModelMeta{
			ID: d.ID, DisplayName: name,
			ContextWindow: md.Limit.Context, MaxTokens: md.Limit.Output,
			Vision:         contains(md.Modalities.Input, "image"),
			Thinking:       md.Reasoning,
			EffortLevels:   levels,
			InputPrice:     base.InputPrice,
			OutputPrice:    base.OutputPrice,
			CacheRead:      base.CacheRead,
			CacheWrite:     base.CacheWrite,
			IsSubscription: true,
			Sources: map[string]string{
				types.FieldDisplayName: types.SourceProvider, types.FieldContextWindow: types.SourceProvider,
				types.FieldMaxTokens: types.SourceProvider, types.FieldVision: types.SourceProvider,
				types.FieldThinking: types.SourceProvider, types.FieldPricing: base.Sources[types.FieldPricing],
			},
		})
	}
	return out, nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// metaOAuthReasoning: Meta's mapping (always an effort; off → minimal), with
// "max" where the catalog says the model takes it.
func (m *MetaOAuth) metaOAuthReasoning(level, model string) *llm.ResponsesReasoning {
	r := metaReasoningFor(level, func() bool {
		if x := m.ModelMeta(model); x != nil {
			return x.EffortLevels["max"]
		}
		return metaModelMeta(model).EffortLevels["max"]
	})
	return r
}

// CompleteStream sends the request with the minted key through the shared
// Responses dialect; a 401 mints again once (a key Meta stopped taking).
func (m *MetaOAuth) CompleteStream(ctx context.Context, req *types.Request, cb types.StreamCallback) (*types.Response, error) {
	for attempt := 0; ; attempt++ {
		key, base, err := m.apiKey(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		resp, err := llm.DoResponsesStream(ctx, m.client, base+"/responses",
			map[string]string{"Authorization": "Bearer " + key},
			&llm.ResponsesRequest{Request: req, ProviderName: "meta-oauth", Reasoning: m.metaOAuthReasoning, PromptCacheKey: metaCacheKey, SendSafetyIdentifier: true}, cb)
		var apiErr *types.ProviderAPIError
		if attempt == 0 && errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
			continue
		}
		return resp, err
	}
}

// Upstream implements Provider: the API with the minted key.
func (m *MetaOAuth) Upstream() (Upstream, error) {
	key, base, err := m.apiKey(context.Background(), false)
	if err != nil {
		return Upstream{}, fmt.Errorf("%w: meta-oauth: %v", ErrNoUpstream, err)
	}
	return Upstream{
		BaseURL: base,
		Headers: map[string]string{"Authorization": "Bearer " + key},
		Allowed: responsesAllow,
		Client:  m.client,
	}, nil
}

// Quota implements QuotaReporter: the mint's usage windows.
func (m *MetaOAuth) Quota(ctx context.Context) (*types.Quota, error) {
	if _, err := m.ResolveCredentials(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoUpstream, err)
	}
	m.credMu.Lock()
	token := m.token
	m.credMu.Unlock()
	mm, err := m.mint(ctx, token)
	if err != nil {
		return nil, err
	}
	now := m.now()
	q := metaOAuthQuota(mm, now)
	m.quotaMu.Lock()
	defer m.quotaMu.Unlock()
	for _, w := range q.Windows {
		if w.Name == "weekly" {
			w := w
			m.lastWeekly = &w
		}
	}
	if mm.SubsUsage == nil {
		// Measured: between 5-hour windows (the last one expired, nothing used
		// in the new one) Meta sends no subs_usage at all — Muse Code itself
		// shows "No usage data (server_sent_no_usage)". Say so, and keep the
		// weekly window of an earlier reading while it has not reset. The
		// 5-hour window is not invented: Meta gives its reset only once used.
		q.Note = "no usage yet in the current 5-hour window: Meta sends no usage until the subscription is used again"
		if w := m.lastWeekly; w != nil && now.Before(w.ResetsAt) {
			kept := *w
			kept.Stale = true
			q.Windows = append(q.Windows, kept)
		}
	}
	return q, nil
}

func metaOAuthQuota(mm *metaMint, now time.Time) *types.Quota {
	q := newQuota("meta-oauth", now)
	q.Plan = mm.SubsTierName
	if mm.SubsUsage == nil {
		return q
	}
	if w := mm.SubsUsage.Window; w != nil {
		label := periodLabel(time.Duration(w.Minutes) * time.Minute)
		if label == "" {
			label = "session"
		}
		q.Windows = append(q.Windows, types.QuotaWindow{Name: "session", Label: label, UsedPercent: clampPercent(w.UsedPercent), ResetsAt: time.Unix(w.ResetsAt, 0).UTC()})
	}
	if w := mm.SubsUsage.Weekly; w != nil {
		q.Windows = append(q.Windows, types.QuotaWindow{Name: "weekly", Label: "Weekly", UsedPercent: clampPercent(w.UsedPercent), ResetsAt: time.Unix(w.ResetsAt, 0).UTC()})
	}
	return q
}
