package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	llm "github.com/gurcuff91/harness/internal/providers/llm"
	"github.com/gurcuff91/harness/types"
)

// Meta serves Meta's Muse models through Meta Model API (api.meta.ai), on the
// OpenAI Responses dialect (llm/openai_responses.go). Design:
// docs/plans/2026-12-26-meta-provider-design.md. MEASURED live, not only read
// (2026-12-26); where the docs and the API disagreed, the API is what is here:
//
//   - The key is "LLM_<id>_<secret>", sent as a Bearer token. GET /v1/models
//     needs it (401 without one or with a bad one), so listing the models is a
//     free way to validate a key.
//   - Responses is the one protocol that carries reasoning across turns
//     (encrypted, replayed by the dialect); on Chat Completions an outside
//     caller's reasoning is redacted, and Meta warns the model then loses the
//     thread in tool loops. Hence this dialect, not openai.go.
//   - /v1/models gives ids only (no context, limits, modalities or prices): the
//     six chat models are kept by prefix and described by metaModels below.
//   - The models ALWAYS reason: effort "none" is a 400. So harness's "off" is
//     sent as "minimal", the lowest there is, and an effort is always sent
//     (left out, Wonder and Ember run at "max", their most expensive level).
//   - A subscription to Muse Code does not reach this API (its credential is
//     "for use with Muse Code only"): this provider is pay-as-you-go only.
const (
	metaURL       = "https://api.meta.ai/v1"
	metaAPIKeyEnv = "META_MODEL_API_KEY" // provider-prefixed like every other; not Meta's own MODEL_API_KEY
)

// metaChatPrefixes are the model families that hold a conversation. Every
// other id /v1/models lists (muse-image-*, muse-video-*, muse-voice-*,
// muse-realtime-voice-*, sam-*) generates or analyses media.
var metaChatPrefixes = []string{"muse-wonder-", "muse-spark-", "muse-ember-"}

// metaRow is what harness knows of a model that /v1/models does not say.
type metaRow struct {
	context, output                int
	cachedPrice, inPrice, outPrice float64 // USD per million tokens
	max                            bool    // accepts effort "max"
}

// metaModels: Meta's model and pricing pages (2026-12-26). The output limit of
// Wonder and Spark is not documented; 131,072 is what Meta's own coding-agent
// guides configure. Ember 1.0 is billed 0.012 / 0.30 / 1.50 on a request over
// 200K input tokens (the whole request): ModelMeta holds one price per model,
// so that tier is not modelled.
var metaModels = map[string]metaRow{
	"muse-wonder-1.0": {1048576, 131072, 0.20, 4.00, 20.00, true},
	"muse-spark-1.3":  {1048576, 131072, 0.15, 1.25, 4.25, true},
	"muse-spark-1.2":  {1048576, 131072, 0.15, 1.25, 4.25, false},
	"muse-spark-1.1":  {1048576, 131072, 0.15, 1.25, 4.25, false},
	"muse-ember-1.1":  {1048576, 524288, 0.002, 0.07, 0.35, true},
	"muse-ember-1.0":  {1048576, 524288, 0.004, 0.10, 0.50, true},
}

// metaFamilyDefault is the row an unknown id of a known family takes (a new
// version appears in /v1/models before harness knows it): its newest model.
var metaFamilyDefault = map[string]string{
	"muse-wonder-": "muse-wonder-1.0",
	"muse-spark-":  "muse-spark-1.3",
	"muse-ember-":  "muse-ember-1.1",
}

// metaCacheKey is sent as prompt_cache_key. Meta's caching is automatic; the
// key only routes requests that share a prefix together, and Meta asks for one
// stable key per application, not one per user or session.
const metaCacheKey = "harness"

// Meta implements Provider for Meta Model API.
type Meta struct {
	apiKey string
	// client streams (no overall timeout: a turn may run for minutes);
	// listClient lists models and has one, so a stalled list never hangs.
	client     *http.Client
	listClient *http.Client
	baseURL    string // a field so a test can point it at a fake
	cache      map[string]types.ModelMeta
	mu         sync.RWMutex
}

func NewMeta() *Meta {
	return &Meta{
		client:     llm.NewProviderClient(0),
		listClient: llm.NewProviderClient(15 * time.Second),
		baseURL:    metaURL,
		cache:      make(map[string]types.ModelMeta),
	}
}

func (m *Meta) Name() string        { return "meta" }
func (m *Meta) DisplayName() string { return "Meta Model API" }
func (m *Meta) Description() string { return describeState(m) }
func (m *Meta) ActivationSource() ActivationSource {
	return activationOfAPIKey("meta", metaAPIKeyEnv, m.apiKey)
}
func (m *Meta) IsActive() bool {
	_, err := m.ResolveCredentials()
	return err == nil
}
func (m *Meta) CredentialType() types.CredentialType { return types.CredTypeAPIKey }

// Dialect implements Provider.
func (m *Meta) Dialect() string { return DialectOpenAIResponses }

// Upstream implements Provider: the API with the stored key and nothing else
// (measured: no client-identification header is needed). Chat Completions is
// allowed too, so an OpenAI SDK pointed at the proxy works with either API.
func (m *Meta) Upstream() (Upstream, error) {
	creds, err := m.ResolveCredentials()
	if err != nil || creds.APIKey == "" {
		return Upstream{}, fmt.Errorf("%w: meta has no API key", ErrNoUpstream)
	}
	return Upstream{
		BaseURL: m.baseURL,
		Headers: map[string]string{"Authorization": "Bearer " + creds.APIKey},
		Allowed: allowList("POST /responses", "POST /chat/completions", "GET /models", "GET /models/:id"),
		Client:  m.client,
	}, nil
}

func (m *Meta) ResolveCredentials() (types.Credentials, error) {
	if m.apiKey != "" {
		return types.APIKeyCredentials(m.apiKey), nil
	}
	v, src, err := resolveAPIKeyErr("meta", metaAPIKeyEnv)
	if err != nil {
		return types.Credentials{}, err // the store failed: never "no credentials"
	}
	if src != ActivationNone {
		m.apiKey = v
		return types.APIKeyCredentials(v), nil
	}
	return types.Credentials{}, fmt.Errorf("no credentials found")
}

func (m *Meta) Connect(creds types.Credentials) error {
	if creds.Type != types.CredTypeAPIKey {
		return fmt.Errorf("meta expects api_key credentials, got %s", creds.Type)
	}
	if creds.APIKey == "" {
		return fmt.Errorf("api_key cannot be empty")
	}
	m.apiKey = creds.APIKey
	m.mu.Lock()
	m.cache = make(map[string]types.ModelMeta)
	m.mu.Unlock()
	if _, err := m.FetchModels(); err != nil {
		m.apiKey = ""
		return fmt.Errorf("invalid credentials: %w", err)
	}
	return storeAPIKey("meta", creds.APIKey)
}

func (m *Meta) Disconnect() error {
	m.mu.Lock()
	m.cache = make(map[string]types.ModelMeta)
	m.mu.Unlock()
	m.apiKey = ""
	return deleteCredential("meta")
}

func (m *Meta) Models() []types.ModelMeta {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]types.ModelMeta, 0, len(m.cache))
	for _, x := range m.cache {
		out = append(out, x)
	}
	return out
}

func (m *Meta) ModelMeta(modelID string) *types.ModelMeta {
	m.mu.RLock()
	x, ok := m.cache[modelID]
	m.mu.RUnlock()
	if ok {
		return &x
	}
	if !metaIsChat(modelID) {
		return nil
	}
	meta := metaModelMeta(modelID)
	return &meta
}

// FetchModels lists the chat models (which validates the key: 401 = invalid).
func (m *Meta) FetchModels() ([]types.ModelMeta, error) {
	creds, err := m.ResolveCredentials()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("GET", m.baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+creds.APIKey)
	resp, err := m.listClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("provider unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("invalid API key")
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, types.NewProviderAPIError("meta", resp.StatusCode, b)
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("failed to parse models response")
	}
	metas := make([]types.ModelMeta, 0, len(list.Data))
	for _, d := range list.Data {
		if metaIsChat(d.ID) {
			metas = append(metas, metaModelMeta(d.ID))
		}
	}
	m.mu.Lock()
	m.cache = make(map[string]types.ModelMeta, len(metas))
	for _, x := range metas {
		m.cache[x.ID] = x
	}
	m.mu.Unlock()
	return metas, nil
}

// metaIsChat reports whether id is a chat model (by family prefix).
func metaIsChat(id string) bool {
	for _, p := range metaChatPrefixes {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}

// metaModelMeta describes a chat model: its row in metaModels (source
// registry), or its family's newest model when harness does not know it yet
// (source inferred). The id itself is the provider's. All take images and
// always reason.
func metaModelMeta(id string) types.ModelMeta {
	row, ok := metaModels[id]
	src := types.SourceRegistry
	if !ok {
		src = types.SourceInferred
		for prefix, def := range metaFamilyDefault {
			if strings.HasPrefix(id, prefix) {
				row = metaModels[def]
			}
		}
	}
	return types.ModelMeta{
		ID:            id,
		DisplayName:   id,
		ContextWindow: row.context,
		MaxTokens:     row.output,
		Vision:        true,
		Thinking:      true,
		EffortLevels:  map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": row.max},
		InputPrice:    row.inPrice,
		OutputPrice:   row.outPrice,
		CacheRead:     row.cachedPrice,
		CacheWrite:    0, // writing to Meta's cache costs nothing
		Sources: map[string]string{
			types.FieldDisplayName:   types.SourceProvider,
			types.FieldContextWindow: src,
			types.FieldMaxTokens:     src,
			types.FieldVision:        src,
			types.FieldThinking:      src,
			types.FieldPricing:       src,
		},
	}
}

// metaReasoning maps harness's thinking level to Meta's effort: always sent,
// "off" (and anything unknown) as "minimal" — these models cannot stop
// reasoning —, "max" only where the model takes it (else "xhigh"), and a
// summary asked for so a frontend can show what the model is doing (Spark
// sends one; Ember did not in any measurement).
func metaReasoning(level, model string) *llm.ResponsesReasoning {
	return metaReasoningFor(level, func() bool { return metaModelMeta(model).EffortLevels["max"] })
}

// metaReasoningFor is the mapping both meta and meta-oauth use: hasMax says
// whether the model takes "max" (each provider knows its models its own way).
func metaReasoningFor(level string, hasMax func() bool) *llm.ResponsesReasoning {
	effort := "minimal"
	switch level {
	case "low", "medium", "high", "xhigh":
		effort = level
	case "max":
		effort = "xhigh"
		if hasMax() {
			effort = "max"
		}
	}
	return &llm.ResponsesReasoning{Effort: effort, Summary: "auto"}
}

// CompleteStream sends the request through the shared Responses dialect.
func (m *Meta) CompleteStream(ctx context.Context, req *types.Request, cb types.StreamCallback) (*types.Response, error) {
	creds, err := m.ResolveCredentials()
	if err != nil {
		return nil, err
	}
	return llm.DoResponsesStream(ctx, m.client, m.baseURL+"/responses",
		map[string]string{"Authorization": "Bearer " + creds.APIKey},
		&llm.ResponsesRequest{Request: req, ProviderName: "meta", Reasoning: metaReasoning, PromptCacheKey: metaCacheKey, SendSafetyIdentifier: true}, cb)
}
