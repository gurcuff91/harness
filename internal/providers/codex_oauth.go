package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gurcuff91/harness/internal/config"
	"github.com/gurcuff91/harness/internal/oauthflow"
	llm "github.com/gurcuff91/harness/internal/providers/llm"
	"github.com/gurcuff91/harness/types"
)

// ── Constants ────────────────────────────────────────────────────────────

// codexTokenURL is a variable so a test can point the refresh at a fake server.
var codexTokenURL = "https://auth.openai.com/oauth/token"

// The ChatGPT Codex backend — the only endpoint the OAuth (ChatGPT-plan)
// token works against (api.openai.com rejects it; the standard openai
// provider covers that route). The Responses dialect, NOT Chat Completions.
const (
	codexResponsesURL = "https://chatgpt.com/backend-api/codex/responses"
	codexModelsURL    = "https://chatgpt.com/backend-api/codex/models"
	codexClientID     = "app_EMoamEEZ73f0CkXaXp7hrann" // Codex CLI's public PKCE client

	// codexDefaultExpiresIn mirrors oauthflow's — used when the token
	// endpoint omits expires_in (~1h in practice).
	codexDefaultExpiresIn = 3600

	// codexOriginator is the FIRST-PARTY originator the backend allowlists
	// (codex_cli_rs / codex_vscode / codex_sdk_ts / "Codex " prefix). An
	// unregistered originator gets 403 on every request — see pi issue #1828.
	// Symmetric with claude-oauth's "fingimos ser Claude Code": harness
	// masquerades as the Codex CLI, and the shared public PKCE client id
	// above is exactly what the CLI itself uses (public by OAuth design —
	// security rests on PKCE, not on the id being secret).
	codexOriginator = "codex_cli_rs"
)

// codexVersion feeds both the User-Agent and /models' client_version query
// param — the same server-side per-model minimal_client_version gating that
// bit harness on the Claude side (claude_code_version_too_old, fixed in
// v0.76.63 via CLAUDE_CLI_VERSION). Hardcode + env override, same pattern.
var codexVersion = envOrDefault("CODEX_CLI_VERSION", "0.144.0")

// codexRefreshClient: bounded timeout, for the same reason claude-oauth's
// refresh client is bounded — the refresh runs while holding the cross-
// process credentials lock, and every other writer of credentials.json waits
// for it (see claude-oauth's oauthRefreshClient).
var codexRefreshClient = llm.NewProviderClient(30 * time.Second)

// ── CodexOAuth ───────────────────────────────────────────────────────────

// CodexOAuth implements Provider using the Codex CLI's ChatGPT subscription.
// Makes requests indistinguishable from codex_cli_rs — uses the ChatGPT
// plan's included usage instead of paying API rates.
type CodexOAuth struct {
	client  *http.Client
	tokens  *codexTokenManager
	session string // stable session ID per harness instance — also the prompt-cache steering hint
	cache   map[string]types.ModelMeta
	mu      sync.RWMutex
}

func NewCodexOAuth() (*CodexOAuth, error) {
	c := &CodexOAuth{
		client:  llm.NewProviderClient(0), // bounded by header/idle timeouts, not a total cap (it cut long healthy streams)
		tokens:  newCodexTokenManager(),
		session: uuid.New().String(),
		cache:   make(map[string]types.ModelMeta),
	}
	return c, nil
}

func (c *CodexOAuth) Name() string                         { return "codex-oauth" }
func (c *CodexOAuth) DisplayName() string                  { return "Codex (ChatGPT)" }
func (c *CodexOAuth) Description() string                  { return describeState(c) }
func (c *CodexOAuth) CredentialType() types.CredentialType { return types.CredTypeOAuth }

func (c *CodexOAuth) ActivationSource() ActivationSource {
	if _, err := c.ResolveCredentials(); err == nil {
		return ActivationCredentials
	}
	return ActivationNone
}
func (c *CodexOAuth) IsActive() bool {
	_, err := c.ResolveCredentials()
	return err == nil
}

// ── Credential management ────────────────────────────────────────────────

// ResolveCredentials reads from the credential chain AND validates the token.
// Chain: cache → credentials.json. Refreshes expired tokens automatically.
func (c *CodexOAuth) ResolveCredentials() (types.Credentials, error) {
	if err := c.loadCredentialsFromSources(); err != nil {
		return types.Credentials{}, err
	}
	tok, err := c.tokens.getValidToken()
	if err != nil {
		return types.Credentials{}, fmt.Errorf("codex-oauth credentials invalid or expired: %w", err)
	}
	creds := *c.tokens.creds
	creds.AccessToken = tok
	return creds, nil
}

func (c *CodexOAuth) loadCredentialsFromSources() error {
	c.tokens.mu.Lock()
	validating := c.tokens.validating
	c.tokens.mu.Unlock()

	if !validating {
		cred, ok, rerr := config.GetCredentialsManager().Credential("codex-oauth")
		if rerr != nil {
			// The store failed to answer: that is "could not read", never
			// "not connected". The LAST KNOWN credentials (memory) stand; with
			// none, report the read failure itself.
			c.tokens.mu.Lock()
			hasMem := c.tokens.creds != nil && c.tokens.creds.AccessToken != ""
			c.tokens.mu.Unlock()
			if hasMem {
				return nil
			}
			return fmt.Errorf("codex-oauth: could not read credentials: %w", rerr)
		}
		if ok && cred.AccessToken != "" {
			creds := codexCredFromDisk(cred)
			c.tokens.mu.Lock()
			c.tokens.creds = &creds
			c.tokens.mu.Unlock()
			return nil
		}
	}
	c.tokens.mu.Lock()
	hasMemCreds := c.tokens.creds != nil && c.tokens.creds.AccessToken != ""
	c.tokens.mu.Unlock()
	if hasMemCreds {
		return nil
	}
	return fmt.Errorf("codex-oauth: no credentials found")
}

// Connect validates OAuth tokens, then persists them — same validation-window
// pattern as ClaudeOAuth.Connect (tokens.validating blocks disk syncs from
// stomping these just-obtained creds mid-FetchModels).
func (c *CodexOAuth) Connect(creds types.Credentials) error {
	if creds.Type != types.CredTypeOAuth {
		return fmt.Errorf("codex-oauth expects oauth credentials, got %s", creds.Type)
	}
	if creds.AccessToken == "" || creds.RefreshToken == "" {
		return fmt.Errorf("access_token and refresh_token cannot be empty")
	}
	// The Codex backend requires ChatGPT-Account-ID on every request. It is
	// extracted from the login flow's id_token; an empty one means the flow
	// couldn't find it — fail loudly at connect time, not at first request.
	if creds.AccountID == "" {
		return fmt.Errorf("account_id cannot be empty (extracted from the login's id_token)")
	}

	c.tokens.mu.Lock()
	c.tokens.creds = &creds
	c.tokens.validating = true
	c.tokens.mu.Unlock()

	if _, err := c.FetchModels(); err != nil {
		c.tokens.mu.Lock()
		c.tokens.creds = nil
		c.tokens.validating = false
		c.tokens.mu.Unlock()
		if strings.Contains(err.Error(), "session expired") {
			return err
		}
		return fmt.Errorf("invalid credentials: %w", err)
	}

	persistCodexCreds(&creds)
	c.tokens.mu.Lock()
	c.tokens.validating = false
	c.tokens.mu.Unlock()
	return nil
}

func (c *CodexOAuth) Disconnect() error { return c.clearCreds() }

func (c *CodexOAuth) clearCreds() error {
	c.tokens.creds = nil
	c.mu.Lock()
	c.cache = make(map[string]types.ModelMeta)
	c.mu.Unlock()
	return config.GetCredentialsManager().DeleteCredential("codex-oauth")
}

// ── Model cache ──────────────────────────────────────────────────────────

func (c *CodexOAuth) Models() []types.ModelMeta {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]types.ModelMeta, 0, len(c.cache))
	for _, m := range c.cache {
		out = append(out, m)
	}
	return out
}

func (c *CodexOAuth) ModelMeta(modelID string) *types.ModelMeta {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if m, ok := c.cache[modelID]; ok {
		cp := m
		return &cp
	}
	return nil
}

func (c *CodexOAuth) FetchModels() ([]types.ModelMeta, error) {
	creds, err := c.ResolveCredentials()
	if err != nil {
		return nil, fmt.Errorf("oauth token invalid: %w", err)
	}
	metas, err := fetchCodexModels(context.Background(), c.listClient(), creds)
	if err != nil {
		return nil, err
	}
	// This provider authenticates via OAuth (a ChatGPT/Codex subscription) —
	// every model it serves is billed as a flat fee. See
	// ModelListing.IsSubscription's doc comment.
	markAllSubscription(metas)
	c.mu.Lock()
	c.cache = make(map[string]types.ModelMeta, len(metas))
	for _, m := range metas {
		c.cache[m.ID] = m
	}
	c.mu.Unlock()
	return metas, nil
}

// ── Streaming ────────────────────────────────────────────────────────────

func (c *CodexOAuth) CompleteStream(ctx context.Context, req *types.Request, cb types.StreamCallback) (*types.Response, error) {
	creds, err := c.ResolveCredentials()
	if err != nil {
		return nil, fmt.Errorf("oauth token: %w", err)
	}

	headers := map[string]string{
		"Authorization": "Bearer " + creds.AccessToken,
		"originator":    codexOriginator,
		"User-Agent":    codexUserAgent(),
		// Header name is "session-id" (hyphen), NOT "session_id" — verified
		// against Codex CLI's own codex-api/src/requests/headers.rs
		// (build_session_headers inserts literal "session-id"/"thread-id").
		// This is the header the backend's prompt-cache router actually keys
		// on; prompt_cache_key in the body is the routing HINT, but shipping
		// the wrong header name here meant every request could land on a
		// different backend worker with no warm cache to write against —
		// the likely root cause of cache_write_tokens reading 0 across an
		// entire live session (investigated 2026-09-10).
		"session-id": c.session,
	}
	if creds.AccountID != "" {
		headers["ChatGPT-Account-ID"] = creds.AccountID
	}
	resp, err := llm.DoResponsesStream(ctx, c.client, codexResponsesURL, headers, codexResponsesRequest(req, c.session), cb)
	// 401/403 = token expired/revoked. auth.openai.com rotates refresh tokens
	// on every refresh, and the tokenManager's own RMW path already handles
	// refresh; a 401 after ResolveCredentials (which just refreshed) means
	// the credential is genuinely dead — surface a re-auth message.
	var apiErr *types.ProviderAPIError
	if errors.As(err, &apiErr) && (apiErr.Status == 401 || apiErr.Status == 403) {
		return nil, fmt.Errorf("codex-oauth session expired (run 'harness connect codex-oauth' to re-authenticate): %w", err)
	}
	return resp, err
}

// codexResponsesRequest is what Codex adds to the shared Responses dialect:
// its name in errors, the conversation id as prompt_cache_key, and its
// thinking levels — Codex has no xhigh/max (both clamp to high) and "off"
// sends no reasoning object (the backend picks the model's own default).
func codexResponsesRequest(req *types.Request, sessionID string) *llm.ResponsesRequest {
	return &llm.ResponsesRequest{
		Request:        req,
		ProviderName:   "codex-oauth",
		PromptCacheKey: sessionID,
		Reasoning:      codexReasoning,
	}
}

func codexReasoning(level, _ string) *llm.ResponsesReasoning {
	switch level {
	case "low", "medium", "high":
		return &llm.ResponsesReasoning{Effort: level}
	case "xhigh", "max":
		return &llm.ResponsesReasoning{Effort: "high"}
	}
	return nil
}

// Dialect implements Provider.
func (c *CodexOAuth) Dialect() string { return DialectOpenAIResponses }

// Upstream implements Provider: the Codex Responses API over the ChatGPT
// subscription — same identity headers CompleteStream sends. The body is the
// caller's responsibility (the backend demands store:false, stream:true and
// instructions).
func (c *CodexOAuth) Upstream() (Upstream, error) {
	creds, err := c.ResolveCredentials()
	if err != nil || creds.AccessToken == "" {
		return Upstream{}, fmt.Errorf("%w: codex-oauth has no valid token", ErrNoUpstream)
	}
	h := map[string]string{
		"Authorization": "Bearer " + creds.AccessToken,
		"originator":    codexOriginator,
		"User-Agent":    codexUserAgent(),
		"session-id":    c.session,
	}
	if creds.AccountID != "" {
		h["ChatGPT-Account-ID"] = creds.AccountID
	}
	return Upstream{
		BaseURL: "https://chatgpt.com/backend-api/codex",
		Headers: h,
		Allowed: allowList("POST /responses", "GET /models", "GET /models/:id"),
		Local:   c.localModels,
		Client:  c.client,
	}, nil
}

// listClient is the client for model listing: the streaming client's
// transport (a test redirects it) with a total timeout, so a stalled list
// never hangs.
func (c *CodexOAuth) listClient() *http.Client {
	return &http.Client{Transport: c.client.Transport, Timeout: 30 * time.Second}
}

// localModels serves GET /models and GET /models/<id> through the proxy in the
// standard OpenAI shape, from Codex's own catalog: its native route needs
// client_version, answers {"models":[{slug, visibility, …}]} and has no
// per-model route, so no OpenAI client (another harness's custom
// openai-responses provider, the official SDKs) could read it. Only the
// models Codex lists for its picker are offered, in its priority order — the
// same set this provider offers itself.
func (c *CodexOAuth) localModels(ctx context.Context, method, path string) (int, []byte, bool) {
	if method != http.MethodGet || (path != "/models" && !strings.HasPrefix(path, "/models/")) {
		return 0, nil, false
	}
	creds, err := c.ResolveCredentials()
	if err != nil {
		return http.StatusConflict, openAIErrorJSON("codex-oauth is not connected"), true
	}
	metas, err := fetchCodexModels(ctx, c.listClient(), creds)
	if err != nil {
		var apiErr *types.ProviderAPIError
		if errors.As(err, &apiErr) {
			return apiErr.Status, openAIErrorJSON(apiErr.Error()), true
		}
		return http.StatusBadGateway, openAIErrorJSON(err.Error()), true
	}
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	all := make([]model, 0, len(metas))
	for _, m := range metas {
		all = append(all, model{ID: m.ID, Object: "model", OwnedBy: "openai"})
	}
	if id, one := strings.CutPrefix(path, "/models/"); one {
		for _, m := range all {
			if m.ID == id {
				b, _ := json.Marshal(m)
				return http.StatusOK, b, true
			}
		}
		return http.StatusNotFound, openAIErrorJSON(fmt.Sprintf("model %q not found", id)), true
	}
	b, _ := json.Marshal(map[string]any{"object": "list", "data": all})
	return http.StatusOK, b, true
}

// openAIErrorJSON is an error body in OpenAI's shape.
func openAIErrorJSON(msg string) []byte {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "invalid_request_error"}})
	return b
}

func codexUserAgent() string {
	return fmt.Sprintf("codex_cli_rs/%s (external, cli)", codexVersion)
}

// ── Models ───────────────────────────────────────────────────────────────

func fetchCodexModels(ctx context.Context, client *http.Client, creds types.Credentials) ([]types.ModelMeta, error) {
	u := fmt.Sprintf("%s?client_version=%s", codexModelsURL, url.QueryEscape(codexVersion))
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, fmt.Errorf("provider unreachable")
	}
	req.Header.Set("Authorization", "Bearer "+creds.AccessToken)
	req.Header.Set("originator", codexOriginator)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", codexUserAgent())
	if creds.AccountID != "" {
		req.Header.Set("ChatGPT-Account-ID", creds.AccountID)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("provider unreachable")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return nil, fmt.Errorf("invalid or expired credentials (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, types.NewProviderAPIError("codex-oauth", resp.StatusCode, body)
	}

	// Cloudflare can return 200-with-HTML (a bot challenge) on this endpoint;
	// detecting that as a loud parse error (rather than caching garbage) is
	// deliberate — see brokk's notes on /models being the more aggressive
	// Cloudflare-gated endpoint.
	if !json.Valid(body) || body[0] != '{' {
		return nil, fmt.Errorf("codex models: non-JSON response (likely a Cloudflare challenge) — retry shortly")
	}
	var result struct {
		Models []struct {
			Slug        string `json:"slug"`
			DisplayName string `json:"display_name"`
			// The Codex endpoint is authoritative for context capacity. Keep
			// this ahead of EnrichMeta: OpenRouter is only a fallback for
			// fields Codex does not provide, and may describe a different
			// deployment/configuration of the same model.
			ContextWindow            int    `json:"context_window"`
			MaxContextWindow         int    `json:"max_context_window"`
			Visibility               string `json:"visibility"`
			Priority                 int    `json:"priority"`
			DefaultReasoningLevel    string `json:"default_reasoning_level"`
			SupportedReasoningLevels []struct {
				Effort      string `json:"effort"`
				Description string `json:"description"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to parse codex models response: %w", err)
	}

	// Keep only "list" (the picker-visible set) — "hide" entries are callable
	// but not shown, "none" is internal-only. Sort by priority descending
	// (higher first), matching the Codex CLI's own picker ordering.
	var visible []struct {
		Slug             string
		DisplayName      string
		Visibility       string
		Priority         int
		ContextWindow    int
		MaxContextWindow int
	}
	for _, m := range result.Models {
		if m.Visibility == "list" {
			visible = append(visible, struct {
				Slug             string
				DisplayName      string
				Visibility       string
				Priority         int
				ContextWindow    int
				MaxContextWindow int
			}{m.Slug, m.DisplayName, m.Visibility, m.Priority, m.ContextWindow, m.MaxContextWindow})
		}
	}
	// priority desc — simple insertion sort over a tiny list (≤ ~15 models),
	// no sort import needed for one comparison.
	for i := 1; i < len(visible); i++ {
		for j := i; j > 0 && visible[j].Priority > visible[j-1].Priority; j-- {
			visible[j], visible[j-1] = visible[j-1], visible[j]
		}
	}

	var metas []types.ModelMeta
	for _, m := range visible {
		contextWindow := m.ContextWindow
		// NOTE: Codex currently reports 272k as the default context_window and
		// 872k as max_context_window for GPT-5.6 Luna/Terra. Use the advertised
		// maximum experimentally as the active budget; revert this preference if
		// the Responses endpoint starts returning prompt-too-long errors.
		if m.MaxContextWindow > 0 {
			contextWindow = m.MaxContextWindow
		}
		meta := llm.EnrichMeta(types.ModelMeta{
			ID:            m.Slug,
			DisplayName:   m.DisplayName,
			ContextWindow: contextWindow,
			// Codex exposes context capacity here, not a generic output-token
			// limit; leave MaxTokens empty so EnrichMeta supplies its fallback.
			MaxTokens: 0,
		})
		metas = append(metas, meta)
	}
	return metas, nil
}

// ── Credential management internals ─────────────────────────────────────

// codexTokenManager mirrors claude-oauth's tokenManager: disk is the source
// of truth (credentials.json, "codex-oauth" key), refreshed via the
// filelock-hardened UpdateCredential RMW path, with an explicit validation
// window during Connect(). Refresh token ROTATION applies here too —
// auth.openai.com issues a fresh refresh_token on every refresh and
// invalidates the old one, so the single-endpoint/no-double-redeem rule is
// just as load-bearing here as it is for Claude.
type codexTokenManager struct {
	mu         sync.Mutex
	creds      *types.Credentials
	validating bool
}

func newCodexTokenManager() *codexTokenManager {
	tm := &codexTokenManager{}
	// A failing store at construction leaves no credentials loaded; every
	// ResolveCredentials re-reads (loadCredentialsFromSources) and reports the
	// failure then, so nothing is lost for good.
	if cred, ok, err := config.GetCredentialsManager().Credential("codex-oauth"); err == nil && ok && cred.AccessToken != "" {
		creds := codexCredFromDisk(cred)
		tm.creds = &creds
	}
	return tm
}

func (tm *codexTokenManager) getValidToken() (string, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.creds == nil {
		return "", fmt.Errorf("not connected")
	}
	if !tm.validating {
		tm.syncFromDisk()
	}
	if tm.creds.ExpiresAt > time.Now().UnixMilli()+expiryBufferMs {
		return tm.creds.AccessToken, nil
	}

	const maxAttempts = 3
	backoff := time.Second
	var accessToken string
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(backoff)
			backoff *= 2
		}
		permanent := false
		updateErr := config.GetCredentialsManager().UpdateCredential("codex-oauth",
			func(cur config.ProviderCredential, ok bool) (config.ProviderCredential, bool, error) {
				if !tm.validating && ok && cur.ExpiresAt > time.Now().UnixMilli()+expiryBufferMs {
					accessToken = cur.AccessToken
					synced := codexCredFromDisk(cur)
					tm.creds = &synced
					return cur, false, nil
				}
				refreshed, err := tm.refresh(tm.creds.RefreshToken)
				if err != nil {
					lastErr = err
					permanent = isAuthError(err)
					return cur, false, err
				}
				tm.creds = refreshed
				accessToken = refreshed.AccessToken
				// codexProviderCredential, NOT claude's oauthProviderCredential:
				// the latter has no AccountID and every refresh used to erase it
				// from disk.
				return codexProviderCredential(refreshed), true, nil
			})
		if updateErr != nil && !permanent {
			return "", fmt.Errorf("token refresh: %w", updateErr)
		}
		if accessToken != "" {
			return accessToken, nil
		}
		if permanent {
			break
		}
	}
	return "", fmt.Errorf("token refresh failed (run 'harness connect codex-oauth' to re-authenticate): %w", lastErr)
}

func (tm *codexTokenManager) syncFromDisk() {
	cred, ok, err := config.GetCredentialsManager().Credential("codex-oauth")
	if err != nil || !ok || cred.AccessToken == "" {
		// err: the store did not answer — keep the last known in-memory
		// credentials (never treat it as disconnected); a refresh that then
		// needs the store reports the failure through UpdateCredential.
		return
	}
	synced := codexCredFromDisk(cred)
	tm.creds = &synced
}

func (tm *codexTokenManager) refresh(refreshToken string) (*types.Credentials, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", codexClientID)
	form.Set("refresh_token", refreshToken)

	req, err := http.NewRequest("POST", codexTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := codexRefreshClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("refresh request (%s): %w", codexTokenURL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("refresh HTTP %d (%s): %s", resp.StatusCode, codexTokenURL, string(body))
	}

	var result struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		IDToken      string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.AccessToken == "" {
		return nil, fmt.Errorf("parse refresh response: %w", err)
	}
	expiresIn := result.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = codexDefaultExpiresIn
	}
	newRefresh := result.RefreshToken
	if newRefresh == "" {
		newRefresh = refreshToken
	}
	// The refresh response may carry a fresh id_token whose account id is the
	// authoritative one — re-extract (same fallback chain as login), keeping
	// the stored value only as a fallback if the new token omits it.
	accountID := oauthflow.ExtractChatGPTAccountID(result.IDToken)
	if accountID == "" {
		accountID = tm.creds.AccountID
	}
	creds := types.OAuthCredentialsWithAccount(
		result.AccessToken,
		newRefresh,
		time.Now().UnixMilli()+int64(expiresIn)*1000,
		tm.creds.SubscriptionType,
		accountID,
	)
	return &creds, nil
}

// codexCredFromDisk rebuilds the credential from the store. A stored credential
// with no account id (every refresh before v0.112.0 erased it) recovers it from
// the access token, a JWT that carries the same chatgpt_account_id claim; the
// next refresh persists it again.
func codexCredFromDisk(cred config.ProviderCredential) types.Credentials {
	accountID := cred.AccountID
	if accountID == "" {
		accountID = oauthflow.ExtractChatGPTAccountID(cred.AccessToken)
	}
	return types.OAuthCredentialsWithAccount(cred.AccessToken, cred.RefreshToken, cred.ExpiresAt, cred.SubscriptionType, accountID)
}

func persistCodexCreds(creds *types.Credentials) {
	_ = config.GetCredentialsManager().SetCredential("codex-oauth", codexProviderCredential(creds))
}

func codexProviderCredential(creds *types.Credentials) config.ProviderCredential {
	return config.ProviderCredential{
		Type:             "oauth",
		AccessToken:      creds.AccessToken,
		RefreshToken:     creds.RefreshToken,
		ExpiresAt:        creds.ExpiresAt,
		SubscriptionType: creds.SubscriptionType,
		AccountID:        creds.AccountID,
	}
}
