package providers

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"

	llm "github.com/gurcuff91/harness/internal/providers/llm"
	"github.com/gurcuff91/harness/types"
)

// CustomResponses implements Provider for a user-configured endpoint that
// speaks the OpenAI Responses API — the "type": "openai-responses" case of
// types.CustomProvider, the third twin of CustomOpenAI and CustomAnthropic.
// Design: docs/plans/2026-12-27-openai-responses-custom-and-safety-identifier-design.md.
//
// The motivating use is SHARING a codex-oauth subscription between harness
// instances: A connects codex-oauth and serves it; B declares a custom
// openai-responses provider whose URL is A's proxy root
// (http://A/api/providers/codex-oauth/proxy). B sends a plain Responses
// request and A adds the Codex identity once. It works for any other
// Responses endpoint too (OpenAI's own, a gateway), keeping the model's
// encrypted reasoning across tool calls — what Chat Completions cannot.
//
// Like the other custom types it knows nothing of any backend: authentication
// is only the configured headers (no API key, always active), models come from
// the standard GET <url>/models, and a thinking level is sent as it is ("off"
// sends no reasoning object, so the backend uses its own default). A level the
// backend does not take is its 400, shown as it is.
type CustomResponses struct {
	customMeta

	name        string
	displayName string
	baseURL     string
	modelsURL   string // "" = <baseURL>/models
	headers     map[string]string
	client      *http.Client
	cache       map[string]types.ModelMeta
	mu          sync.RWMutex

	// fetchModelsFn, if set, REPLACES the default model discovery — the hook
	// admin.RegisterResponses exposes as ProviderWithFetchModels.
	fetchModelsFn func() ([]types.ModelMeta, error)
}

var _ Provider = (*CustomResponses)(nil)

// NewCustomResponses builds a CustomResponses named name from a settings entry.
func NewCustomResponses(name string, cfg types.CustomProvider) *CustomResponses {
	return &CustomResponses{
		customMeta:  customMeta{fromSettings: true, settingsCfg: cfg},
		name:        name,
		displayName: cfg.Display,
		baseURL:     cfg.URL,
		modelsURL:   cfg.ModelsURL,
		headers:     cfg.Headers,
		client:      llm.NewProviderClient(0),
		cache:       make(map[string]types.ModelMeta),
	}
}

func (o *CustomResponses) Name() string { return o.name }

func (o *CustomResponses) DisplayName() string {
	if o.displayName != "" {
		return o.displayName
	}
	return o.name
}

func (o *CustomResponses) Description() string { return describeState(o) }

// Dialect implements Provider.
func (o *CustomResponses) Dialect() string { return DialectOpenAIResponses }

// CredentialType is CredTypeNone — authentication is entirely via headers.
func (o *CustomResponses) CredentialType() types.CredentialType { return types.CredTypeNone }

func (o *CustomResponses) ResolveCredentials() (types.Credentials, error) {
	return types.Credentials{Type: types.CredTypeNone}, nil
}

func (o *CustomResponses) ActivationSource() ActivationSource { return ActivationAuto }

// IsActive is always true — there is no credential to be missing.
func (o *CustomResponses) IsActive() bool { return true }

// Connect is not supported — see CustomOpenAI.Connect.
func (o *CustomResponses) Connect(_ types.Credentials) error {
	return fmt.Errorf("%s authenticates entirely via its configured headers — connect/disconnect not applicable", o.name)
}

// Disconnect is not supported — see Connect.
func (o *CustomResponses) Disconnect() error {
	return fmt.Errorf("%s authenticates entirely via its configured headers — connect/disconnect not applicable", o.name)
}

func (o *CustomResponses) Models() []types.ModelMeta {
	o.mu.RLock()
	defer o.mu.RUnlock()
	out := make([]types.ModelMeta, 0, len(o.cache))
	for _, m := range o.cache {
		out = append(out, m)
	}
	return out
}

func (o *CustomResponses) ModelMeta(modelID string) *types.ModelMeta {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if m, ok := o.cache[modelID]; ok {
		cp := m
		return &cp
	}
	return nil
}

// FetchModels lists the endpoint's models with the standard OpenAI list (the
// same reader custom "openai" providers use), enriched by the catalog.
func (o *CustomResponses) FetchModels() ([]types.ModelMeta, error) {
	var metas []types.ModelMeta
	var err error
	if o.fetchModelsFn != nil {
		metas, err = o.fetchModelsFn()
	} else {
		metas, err = fetchCustomOpenAIModels(o.name, strings.TrimRight(o.baseURL, "/"), o.modelsURL, o.headers)
	}
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	o.cache = make(map[string]types.ModelMeta, len(metas))
	for _, m := range metas {
		o.cache[m.ID] = m
	}
	o.mu.Unlock()
	return metas, nil
}

// customResponsesReasoning sends a level as it is; "off" (or none) sends no
// reasoning object, leaving the backend's own default.
func customResponsesReasoning(level, _ string) *llm.ResponsesReasoning {
	switch level {
	case "", "off":
		return nil
	}
	return &llm.ResponsesReasoning{Effort: level}
}

// CompleteStream sends the request through the shared Responses dialect with
// only the configured headers.
func (o *CustomResponses) CompleteStream(ctx context.Context, req *types.Request, cb types.StreamCallback) (*types.Response, error) {
	url := strings.TrimRight(o.baseURL, "/") + "/responses"
	return llm.DoResponsesStream(ctx, o.client, url, o.headers,
		&llm.ResponsesRequest{Request: req, ProviderName: o.name, Reasoning: customResponsesReasoning, SendSafetyIdentifier: true}, cb)
}

// responsesAllow is the allowlist of a Responses-dialect endpoint.
var responsesAllow = allowList("POST /responses", "GET /models", "GET /models/:id")

// Upstream implements Provider: the declared endpoint with its static headers,
// so instances chain (C → B → A, where A's codex-oauth adds the identity).
func (o *CustomResponses) Upstream() (Upstream, error) {
	h := make(map[string]string, len(o.headers))
	for k, v := range o.headers {
		h[k] = v
	}
	return Upstream{
		BaseURL: strings.TrimRight(o.baseURL, "/"),
		Headers: h,
		Allowed: responsesAllow,
		Client:  o.client,
	}, nil
}
