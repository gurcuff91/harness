package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gurcuff91/harness/internal/config"
	"github.com/gurcuff91/harness/internal/providers/llm"
	"github.com/gurcuff91/harness/types"
)

// modelListClient is for the providers' short, non-streaming model-listing
// and validation calls: on the provider transport (no shared fate with the
// embedding process) with a total timeout, so a stalled listing can never
// hang admin.Providers.Models.
var modelListClient = llm.NewProviderClient(30 * time.Second)

// Provider is the core interface implemented by all LLM providers.
// It lives in providers/ (not providers/llm/) because it's the contract
// of the providers package, not an implementation detail.

// Provider abstracts LLM API differences.
// All providers implement streaming — there is no non-streaming fallback.
// Messages are provider-agnostic (types.Message) — each provider translates
// to its own wire format internally before making API calls.
type Provider interface {
	// CompleteStream sends a request and streams events via callback.
	// The final types.Response is returned when the stream completes.
	CompleteStream(ctx context.Context, req *types.Request, cb types.StreamCallback) (*types.Response, error)
	// Name returns the provider slug (e.g. "anthropic", "openai", "ollama").
	Name() string
	// DisplayName returns the human-friendly provider name (e.g. "OpenAI",
	// "Anthropic API", "Claude Code"). Used for UI rendering in palettes/menus.
	DisplayName() string
	// Description returns a short, dynamic blurb about the provider's current
	// state — e.g. "12 models" when connected, "subscription" for OAuth, or
	// "not connected" when inactive. Computed live, not hardcoded.
	Description() string
	// IsActive returns true if this provider has valid credentials and is reachable.
	IsActive() bool
	// Models returns the cached model list for this provider.
	// Fast, no API call — populated by FetchModels().
	Models() []types.ModelMeta
	// FetchModels refreshes the internal model cache from the provider API.
	// Each model is fully enriched: capabilities from the provider API
	// and pricing from the OpenRouter catalog.
	// Returns error if credentials are invalid or provider is unreachable.
	FetchModels() ([]types.ModelMeta, error)
	// ModelMeta returns capability and pricing metadata for a specific model ID.
	// Checks the provider's cache first; falls back to the registry and name inference.
	// Returns nil if nothing is known about the model.
	ModelMeta(modelID string) *types.ModelMeta

	// Dialect names the wire dialect of this provider's native API — what the
	// proxy speaks and what a client must send through it: one of the Dialect*
	// constants.
	Dialect() string

	// Upstream resolves how to reach this provider's NATIVE API on a caller's
	// behalf (base URL, authentication headers with any OAuth token already
	// refreshed, allowed paths, and the claude-oauth body rewrite) — what the
	// server's transparent proxy (/api/providers/{name}/proxy/*) forwards
	// through. Returns an error wrapping ErrNoUpstream when the provider isn't
	// usable right now (no credentials). Headers come from the same builders
	// CompleteStream uses.
	Upstream() (Upstream, error)

	// CredentialType returns what kind of credentials this provider expects.
	CredentialType() types.CredentialType

	// ResolveCredentials reads from the credential chain.
	ResolveCredentials() (types.Credentials, error)

	// ActivationSource returns how this provider was activated.
	ActivationSource() ActivationSource

	// Connect saves credentials, validates them by fetching models,
	// and activates the provider. On failure, credentials are rolled back.
	Connect(creds types.Credentials) error

	// Disconnect clears all credentials and deactivates the provider.
	Disconnect() error
}

// Wire dialects a provider's native API can speak (Provider.Dialect).
const (
	DialectAnthropic       = "anthropic"        // Messages API
	DialectOpenAI          = "openai"           // Chat Completions
	DialectOpenAIResponses = "openai-responses" // Responses API (codex-oauth)
	DialectOllama          = "ollama"           // OpenAI-compatible /v1 plus native /api
)

// ActivationSource describes how a provider got its credentials.
type ActivationSource string

const (
	// ActivationNone — provider is not active.
	ActivationNone ActivationSource = "none"
	// ActivationCredentials — activated via credentials.json (manageable by TUI).
	ActivationCredentials ActivationSource = "credentials"
	// ActivationEnvVar — activated via environment variable (de-facto, not manageable).
	ActivationEnvVar ActivationSource = "envvar"
	// ActivationAuto — auto-detected (e.g. ollama running locally, not manageable).
	ActivationAuto ActivationSource = "auto"
)

// describeState builds the dynamic Description shared by all providers, in a
// uniform two-segment format: "<auth type> · <state>".
//
//	auth type — stable nature of the provider: "subscription" (OAuth),
//	            "API key", or "local" (auto-detected, e.g. Ollama).
//	state     — dynamic: "N models" when connected, else "not connected".
//
// Examples:
//
//	subscription · 8 models
//	API key · 12 models
//	local · 2 models
//	API key · not connected
//
// Every provider's Description() delegates here so the wording stays identical
// across the registry.
func describeState(p Provider) string {
	var authType string
	switch p.CredentialType() {
	case types.CredTypeOAuth:
		authType = "subscription"
	case types.CredTypeAPIKey:
		authType = "API key"
	default: // CredTypeNone — auto-detected local providers
		authType = "local"
	}

	state := "not connected"
	if p.IsActive() {
		if n := len(p.Models()); n > 0 {
			state = fmt.Sprintf("%d models", n)
		} else {
			state = "connected"
		}
	}
	return authType + " · " + state
}

// ── API-key credential helpers ────────────────────────────────────────────
// Shared by the api_key providers so the env→credential cascade lives in ONE
// place (the provider only supplies its env-var name).

// resolveAPIKey applies the api-key cascade: environment variable first, then
// the stored credential. Returns the resolved key ("" if none) and the
// ActivationSource that produced it — so a provider's ResolveCredentials and
// ActivationSource share one source of truth.
//
// A store that FAILS to answer is not "no key": resolveAPIKeyErr reports the
// failure, which resolveAPIKey (kept for callers with nowhere to show it)
// collapses to ActivationNone.
func resolveAPIKey(provider, envVar string) (string, ActivationSource) {
	key, src, _ := resolveAPIKeyErr(provider, envVar)
	return key, src
}

// resolveAPIKeyErr is resolveAPIKey that also returns the credentials store's
// failure (an env var still wins, with no error). On failure the key is ""
// and the source ActivationNone, and err says why: "could not read", not
// "not connected".
func resolveAPIKeyErr(provider, envVar string) (key string, src ActivationSource, err error) {
	if v := os.Getenv(envVar); v != "" {
		return v, ActivationEnvVar, nil
	}
	v, ok, err := config.GetCredentialsManager().APIKey(provider)
	if err != nil {
		return "", ActivationNone, fmt.Errorf("reading the %s credential: %w", provider, err)
	}
	if ok {
		return v, ActivationCredentials, nil
	}
	return "", ActivationNone, nil
}

// activationOfAPIKey is the ActivationSource of an api_key provider. When the
// credentials store fails to answer, the LAST KNOWN state stands: a provider
// that already resolved a key (cached) stays connected instead of silently
// flipping to disconnected because of a transport failure.
func activationOfAPIKey(provider, envVar, cached string) ActivationSource {
	_, src, err := resolveAPIKeyErr(provider, envVar)
	if err != nil && cached != "" {
		return ActivationCredentials
	}
	return src
}

// storeAPIKey persists an API key for a provider as a typed credential.
func storeAPIKey(provider, key string) error {
	return config.GetCredentialsManager().SetCredential(provider,
		config.ProviderCredential{Type: "api_key", APIKey: key})
}

// deleteCredential removes a provider's stored credential.
func deleteCredential(provider string) error {
	return config.GetCredentialsManager().DeleteCredential(provider)
}

// ── ModelMeta.IsSubscription helpers ───────────────────────────────────────
// Shared by every provider's FetchModels that needs to mark its models as
// flat-fee subscriptions (types.ModelListing's doc comment explains the full
// per-provider policy: unconditional for OAuth-only providers and OpenCode
// Go, heuristic for MiniMax's "sk-cp-" Token Plan key prefix).

// markAllSubscription sets ModelMeta.IsSubscription = true on every model —
// used by providers where EVERY model is unconditionally a flat-fee
// subscription (claude-oauth, codex-oauth, opencode-go).
func markAllSubscription(metas []types.ModelMeta) {
	for i := range metas {
		metas[i].IsSubscription = true
	}
}

// rejectedKey reads a key-validation response: nil unless the provider refused
// the key (401/403), in which case the error carries the provider's own reason
// when its body has one ("invalid API key: api_key_expired") — what a bare
// "invalid API key" hid. The body is closed.
func rejectedKey(resp *http.Response) error {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if reason := keyRejectionReason(body); reason != "" {
		return fmt.Errorf("invalid API key: %s", reason)
	}
	return fmt.Errorf("invalid API key (HTTP %d)", resp.StatusCode)
}

// keyRejectionReason pulls a short reason out of an error body: the common
// shapes {"error":"x"}, {"error":{"code":"x","type":"y","message":"z"}},
// {"message":"x"}, {"type":"x"}. A specific code ("api_key_expired") wins
// over a generic type ("authentication_error"). Empty when none is found.
func keyRejectionReason(body []byte) string {
	var v map[string]any
	if json.Unmarshal(body, &v) != nil {
		return ""
	}
	pick := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	if e, ok := v["error"].(map[string]any); ok {
		if r := pick(e, "code", "type", "message"); r != "" {
			return r
		}
	}
	return pick(v, "error", "code", "type", "message")
}
