package providers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gurcuff91/harness/internal/config"
	llm "github.com/gurcuff91/harness/internal/providers/llm"
	"github.com/gurcuff91/harness/types"
)

// ── Constants ────────────────────────────────────────────────────────────

const (
	anthropicOAuthAPI = "https://api.anthropic.com/v1/messages"
	oauthClientID     = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	expiryBufferMs    = 60_000

	// Claude Code stealth identity
	billingSalt   = "59cf53e54c78"
	toolExtPrefix = "mcp__x__" // prefix for harness tools exposed as CC extension tools (short = fewer tokens)
	mcpToolPrefix = "mcp__"    // any already-namespaced MCP tool (mcp__server__tool)
)

// oauthTokenURL is the single OAuth token endpoint. Anthropic migrated it over
// time (claude.ai → console.anthropic.com → platform.claude.com); we target
// only the newest. An earlier version tried two endpoints in series as a
// migration fallback, but with a SINGLE-USE refresh token that's a corruption
// vector, not resilience: if the first endpoint redeems the token but its
// response is lost (timeout/proxy), the fallback redeems the now-consumed token
// again → permanent invalid_grant. Both endpoints were verified live and
// identical at design time, so the fallback bought no real resilience anyway. If
// this endpoint ever migrates, it's a one-line change plus a reconnect.
const oauthTokenURL = "https://platform.claude.com/v1/oauth/token"

// oauthRefreshClient is used ONLY for the refresh request. It has a bounded
// timeout so a refresh can never hang indefinitely — critical because the
// refresh runs while holding the cross-process credentials lock, and every other
// writer of credentials.json waits for it (filelock waits up to 2 minutes; an
// older harness binary sharing the home reclaims a lock older than 45 s, which
// would mean a double redemption). Distinct
// from c.client (streaming, bounded by the provider transport's header/idle
// timeouts) and from http.DefaultClient (0 = infinite, what this code used
// before).
var oauthRefreshClient = llm.NewProviderClient(30 * time.Second)

var ccVersion = envOrDefault("CLAUDE_CLI_VERSION", "2.1.290")

// ── ClaudeOAuth ──────────────────────────────────────────────────────────

// ClaudeOAuth implements Provider using Claude Code's OAuth subscription.
// Makes requests indistinguishable from Claude Code — uses your existing
// subscription instead of paying API rates.
type ClaudeOAuth struct {
	client  *http.Client
	tokens  *tokenManager // private — token lifecycle is internal
	session string        // stable session ID per harness instance
	cache   map[string]types.ModelMeta
	mu      sync.RWMutex
}

func NewClaudeOAuth() (*ClaudeOAuth, error) {
	c := &ClaudeOAuth{
		client:  llm.NewProviderClient(0), // bounded by header/idle timeouts, not a total cap (it cut long healthy streams)
		tokens:  newTokenManager(),
		session: uuid.New().String(),
		cache:   make(map[string]types.ModelMeta),
	}
	return c, nil
}

func (c *ClaudeOAuth) Name() string        { return "claude-oauth" }
func (c *ClaudeOAuth) DisplayName() string { return "Claude Code" }
func (c *ClaudeOAuth) Description() string { return describeState(c) }

func (c *ClaudeOAuth) ActivationSource() ActivationSource {
	if _, err := c.ResolveCredentials(); err == nil {
		return ActivationCredentials
	}
	return ActivationNone
}
func (c *ClaudeOAuth) IsActive() bool {
	_, err := c.ResolveCredentials()
	return err == nil
}

func (c *ClaudeOAuth) CredentialType() types.CredentialType { return types.CredTypeOAuth }

// ── Credential management ────────────────────────────────────────────────

// ResolveCredentials reads from the credential chain AND validates the token.
// Chain: cache → credentials.json.
// Refreshes expired tokens automatically.
// Returns error if no credentials found or refresh fails (revoked).
func (c *ClaudeOAuth) ResolveCredentials() (types.Credentials, error) {
	if err := c.loadCredentialsFromSources(); err != nil {
		return types.Credentials{}, err
	}
	tok, err := c.tokens.getValidToken()
	if err != nil {
		return types.Credentials{}, fmt.Errorf("claude-oauth credentials invalid or expired: %w", err)
	}
	creds := *c.tokens.creds
	creds.AccessToken = tok
	return creds, nil
}

// loadCredentialsFromSources populates tokens.creds from credentials.json.
// Disk is the source of truth: it always wins, EXCEPT while Connect() is mid-
// validation (tokens.validating), when the in-memory creds being validated
// must not be clobbered by whatever unrelated account is currently on disk.
func (c *ClaudeOAuth) loadCredentialsFromSources() error {
	c.tokens.mu.Lock()
	validating := c.tokens.validating
	c.tokens.mu.Unlock()

	if !validating {
		cred, ok, rerr := config.GetCredentialsManager().Credential("claude-oauth")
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
			return fmt.Errorf("claude-oauth: could not read credentials: %w", rerr)
		}
		if ok && cred.AccessToken != "" {
			creds := types.OAuthCredentials(cred.AccessToken, cred.RefreshToken, cred.ExpiresAt, cred.SubscriptionType)
			c.tokens.mu.Lock()
			c.tokens.creds = &creds
			c.tokens.mu.Unlock()
			return nil
		}
	}
	// No disk entry, or mid-validation — fall back to in-memory (e.g. set
	// during Connect(), or an account with no persisted creds yet).
	c.tokens.mu.Lock()
	hasMemCreds := c.tokens.creds != nil && c.tokens.creds.AccessToken != ""
	c.tokens.mu.Unlock()
	if hasMemCreds {
		return nil
	}
	return fmt.Errorf("claude-oauth: no credentials found")
}

// Connect validates OAuth tokens, then persists them. During validation,
// tokens.validating is set so no concurrent getValidToken() call overwrites
// these just-obtained creds with whatever unrelated account is on disk.
func (c *ClaudeOAuth) Connect(creds types.Credentials) error {
	if creds.Type != types.CredTypeOAuth {
		return fmt.Errorf("claude-oauth expects oauth credentials, got %s", creds.Type)
	}
	if creds.AccessToken == "" {
		return fmt.Errorf("access_token cannot be empty")
	}
	if creds.RefreshToken == "" {
		return fmt.Errorf("refresh_token cannot be empty")
	}

	// Validate first (in-memory only). validating=true blocks disk syncs from
	// stomping these creds for the duration of the FetchModels() call below.
	c.tokens.mu.Lock()
	c.tokens.creds = &creds
	c.tokens.validating = true
	c.tokens.mu.Unlock()

	if _, err := c.FetchModels(); err != nil {
		c.tokens.mu.Lock()
		c.tokens.creds = nil
		c.tokens.validating = false
		c.tokens.mu.Unlock()
		// If the stored session is stale, the refresh inside FetchModels already
		// produced an actionable message — surface it directly instead of wrapping
		// it in a generic "invalid credentials".
		if strings.Contains(err.Error(), "session expired") {
			return err
		}
		return fmt.Errorf("invalid credentials: %w", err)
	}

	// Persist — the new account is now the disk source of truth for everyone.
	persistOAuthCreds(&creds)
	c.tokens.mu.Lock()
	c.tokens.validating = false
	c.tokens.mu.Unlock()
	return nil
}

func (c *ClaudeOAuth) Disconnect() error { return c.clearCreds() }

func (c *ClaudeOAuth) clearCreds() error {
	c.tokens.creds = nil
	c.mu.Lock()
	c.cache = make(map[string]types.ModelMeta)
	c.mu.Unlock()
	return config.GetCredentialsManager().DeleteCredential("claude-oauth")
}

// ── Model cache ──────────────────────────────────────────────────────────

func (c *ClaudeOAuth) Models() []types.ModelMeta {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]types.ModelMeta, 0, len(c.cache))
	for _, m := range c.cache {
		out = append(out, m)
	}
	return out
}

func (c *ClaudeOAuth) ModelMeta(modelID string) *types.ModelMeta {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if m, ok := c.cache[modelID]; ok {
		cp := m
		return &cp
	}
	return nil
}

func (c *ClaudeOAuth) FetchModels() ([]types.ModelMeta, error) {
	tok, err := c.tokens.getValidToken()
	if err != nil {
		return nil, fmt.Errorf("oauth token invalid: %w", err)
	}
	metas, err := fetchAnthropicModels(tok)
	if err != nil {
		return nil, err
	}
	// This provider authenticates via OAuth (a Claude subscription, e.g. Max)
	// — every model it serves is billed as a flat fee, unlike the sibling
	// api-key Anthropic provider (which shares fetchAnthropicModels but must
	// NOT get this flag). See ModelListing.IsSubscription's doc comment.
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

func (c *ClaudeOAuth) CompleteStream(ctx context.Context, req *types.Request, cb types.StreamCallback) (*types.Response, error) {
	// Get token under lock, release before HTTP call
	c.mu.Lock()
	token, err := c.tokens.getValidToken()
	c.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("oauth token: %w", err)
	}
	if token == "" {
		return nil, fmt.Errorf("oauth: empty token")
	}

	// Pre-resolve thinking from ModelMeta (authoritative)
	thinkingFull := llm.BuildAnthropicThinkingFromMeta(c.ModelMeta(req.Model), req.ThinkingLevel, req.MaxTokens)

	// Pre-build wire messages (OAuth: drop non-redacted thinking + cache_control)
	wireMsgs := buildWireMessages(req.Messages)

	// CC identity headers (billing header needs wire messages)
	billingHeader := buildBillingHeader(wireMsgs)
	headers := buildCCHeaders(token, billingHeader, c.session)

	// Interleaved-thinking beta only for non-adaptive models
	if req.ThinkingLevel != "" && req.ThinkingLevel != "off" && thinkingFull.OutputConfig == nil {
		headers["anthropic-beta"] += ",interleaved-thinking-2025-05-14"
	}

	anthrReq := &llm.AnthropicRequest{
		Request:        req,
		ThinkingConfig: &thinkingFull,
		WireMessages:   wireMsgs,
		SystemBlocks:   buildSystemBlocks(req.SystemPrompt),
		Tools:          buildOAuthTools(req.Tools),
		UnmapTool:      unmapToolNameFromCC,
	}

	return llm.DoAnthropicStream(ctx, c.client, anthropicOAuthAPI, token, anthrReq, headers, cb)
}

// Dialect implements Provider.
func (c *ClaudeOAuth) Dialect() string { return DialectAnthropic }

// Upstream implements Provider: Anthropic's native API over the Claude Code
// subscription. The token is refreshed here (same locking as CompleteStream),
// the headers are the Claude Code identity ones, and the body rewrite makes a
// plain Messages request acceptable to the subscription backend — identity
// system block, tool-name mapping both ways, billing header.
func (c *ClaudeOAuth) Upstream() (Upstream, error) {
	c.mu.Lock()
	token, err := c.tokens.getValidToken()
	c.mu.Unlock()
	if err != nil || token == "" {
		return Upstream{}, fmt.Errorf("%w: claude-oauth has no valid token", ErrNoUpstream)
	}
	return Upstream{
		BaseURL:         "https://api.anthropic.com",
		Headers:         buildCCHeaders(token, "", c.session),
		Allowed:         anthropicAllow,
		Rewrite:         rewriteClaudeOAuthBody,
		RewriteResponse: unmapClaudeOAuthResponse,
		Client:          c.client,
	}, nil
}

// ── Request builders ─────────────────────────────────────────────────────

var ephemeralCC = &llm.AnthropicCacheControl{Type: "ephemeral"}

func buildOAuthTools(defs []types.ToolDef) []llm.AnthropicTool {
	tools := make([]llm.AnthropicTool, len(defs))
	for i, t := range defs {
		tools[i] = llm.AnthropicTool{
			Name:                mapToolNameToCC(t.Name),
			Description:         t.Description,
			InputSchema:         t.InputSchema,
			EagerInputStreaming: true,
		}
	}
	if len(tools) > 0 {
		tools[len(tools)-1].CacheControl = ephemeralCC
	}
	return tools
}

func buildSystemBlocks(systemPrompt string) []map[string]any {
	blocks := []map[string]any{{
		"type":          "text",
		"text":          "You are Claude Code, Anthropic's official CLI for Claude.",
		"cache_control": map[string]string{"type": "ephemeral"},
	}}
	if systemPrompt != "" {
		blocks = append(blocks, map[string]any{
			"type":          "text",
			"text":          systemPrompt,
			"cache_control": map[string]string{"type": "ephemeral"},
		})
	}
	return blocks
}

func buildWireMessages(messages []types.Message) []json.RawMessage {
	wire := make([]json.RawMessage, 0, len(messages))
	for _, m := range messages {
		for _, w := range translateMessageOAuth(m) {
			wire = append(wire, w)
		}
	}
	return addLastUserCacheControl(wire)
}

// translateMessageOAuth converts messages for OAuth:
// drops non-redacted thinking (saves ~1-2K tokens/turn), keeps only signatures.
func translateMessageOAuth(msg types.Message) []json.RawMessage {
	switch msg.Role {
	case types.RoleUser:
		return llm.TranslateMessageToAnthropic(msg)
	case types.RoleAssistant:
		var content []map[string]any
		for _, p := range msg.Parts {
			switch {
			case p.Thinking != nil:
				// Only redacted thinking (signature, zero token cost).
				// Non-redacted dropped — unbounded token growth otherwise.
				// (OpenAIItemID set = a Responses backend's payload, not ours.)
				if p.Thinking.Signature != "" && p.Thinking.Content == "" && p.Thinking.OpenAIItemID == "" {
					content = append(content, map[string]any{
						"type": "redacted_thinking",
						"data": p.Thinking.Signature,
					})
				}
			case p.Text != "":
				content = append(content, map[string]any{"type": "text", "text": p.Text})
			case p.ToolCall != nil:
				content = append(content, map[string]any{
					"type":  "tool_use",
					"id":    p.ToolCall.ID,
					"name":  mapToolNameToCC(p.ToolCall.Name),
					"input": json.RawMessage(p.ToolCall.Input),
				})
			}
		}
		if len(content) == 0 {
			return nil
		}
		d, _ := json.Marshal(map[string]any{"role": "assistant", "content": content})
		return []json.RawMessage{d}
	}
	return nil
}

// addLastUserCacheControl marks the last text/tool_result in the last user
// message for prompt caching (~90% cost reduction on cache hits).
func addLastUserCacheControl(msgs []json.RawMessage) []json.RawMessage {
	for i := len(msgs) - 1; i >= 0; i-- {
		var msg map[string]any
		if err := json.Unmarshal(msgs[i], &msg); err != nil || msg["role"] != "user" {
			continue
		}
		content, ok := msg["content"].([]any)
		if !ok {
			msg["content"] = []any{map[string]any{
				"type": "text", "text": msg["content"],
				"cache_control": map[string]string{"type": "ephemeral"},
			}}
		} else {
			for j := len(content) - 1; j >= 0; j-- {
				block, ok := content[j].(map[string]any)
				if !ok {
					continue
				}
				t, _ := block["type"].(string)
				if t == "text" || t == "tool_result" {
					block["cache_control"] = map[string]string{"type": "ephemeral"}
					content[j] = block
					break
				}
			}
			msg["content"] = content
		}
		data, _ := json.Marshal(msg)
		msgs[i] = data
		return msgs
	}
	return msgs
}

// ── Claude Code stealth identity ─────────────────────────────────────────

// Tool-name mapping for claude-oauth (Claude Code backend).
//
// Most harness built-ins already share Claude Code's canonical names
// (Bash/Read/Write/Edit/Skill) and pass through unchanged. The ONLY built-ins
// whose names differ are Fetch → WebFetch and Ask → AskUserQuestion: under a
// generic extension name, haiku wrote the Ask call as text 5 times in 40; under
// Claude Code's own, 0 in 20. MCP tools already carry the canonical
// mcp__<server>__<tool> form and must NOT be re-prefixed. Anything else (e.g.
// Subagent, or future built-ins without a CC equivalent) is exposed as an
// extension tool via the mcp__ext__ prefix.
var ccOutbound = map[string]string{
	"Fetch":       "WebFetch",
	types.AskTool: "AskUserQuestion",
}
var ccInbound = map[string]string{
	"WebFetch":        "Fetch",
	"AskUserQuestion": types.AskTool,
}

func mapToolNameToCC(name string) string {
	if cc, ok := ccOutbound[name]; ok {
		return cc
	}
	// Already-namespaced MCP tools pass through as-is (no double prefix).
	if strings.HasPrefix(name, mcpToolPrefix) {
		return name
	}
	// Known CC-native built-ins pass through unchanged.
	if ccNativeTools[name] {
		return name
	}
	// Everything else (Subagent, future custom tools) → extension tool.
	return toolExtPrefix + name
}

// ccNativeTools are harness tools whose names already match Claude Code's, so
// they pass through without prefixing.
var ccNativeTools = map[string]bool{
	"Bash": true, "Read": true, "Write": true, "Edit": true, "Skill": true,
}

func unmapToolNameFromCC(name string) string {
	if h, ok := ccInbound[name]; ok {
		return h
	}
	if strings.HasPrefix(name, toolExtPrefix) {
		return strings.TrimPrefix(name, toolExtPrefix)
	}
	return name
}

// buildCCHeaders returns Claude Code identity headers as a map.
func buildCCHeaders(token, billingHeader, sessionID string) map[string]string {
	headers := map[string]string{
		"Authorization":     "Bearer " + token,
		"anthropic-version": "2023-06-01",
		"anthropic-beta":    "claude-code-20250219,oauth-2025-04-20",
		"anthropic-dangerous-direct-browser-access": "true",
		"x-app":                    "cli",
		"user-agent":               "claude-cli/" + ccVersion + " (external, cli)",
		"x-client-request-id":      uuid.New().String(),
		"X-Claude-Code-Session-Id": sessionID,
	}
	if billingHeader != "" {
		headers["x-anthropic-billing-header"] = billingHeader
	}
	return headers
}

// setCCHeaders sets Claude Code identity headers on an http.Request (kept for compatibility).
func setCCHeaders(req *http.Request, token, billingHeader, sessionID string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "claude-code-20250219,oauth-2025-04-20")
	req.Header.Set("anthropic-dangerous-direct-browser-access", "true")
	req.Header.Set("x-app", "cli")
	req.Header.Set("user-agent", "claude-cli/"+ccVersion+" (external, cli)")
	req.Header.Set("x-client-request-id", uuid.New().String())
	req.Header.Set("X-Claude-Code-Session-Id", sessionID)
	if billingHeader != "" {
		req.Header.Set("x-anthropic-billing-header", billingHeader)
	}
}

func buildBillingHeader(messages []json.RawMessage) string {
	text := extractFirstUserText(messages)
	sampled := sampleChars(text, []int{4, 7, 20})
	suffix := sha256hex(billingSalt + sampled + ccVersion)[:3]
	cch := sha256hex(text)[:5]
	return fmt.Sprintf("cc_version=%s.%s; cc_entrypoint=cli; cch=%s;", ccVersion, suffix, cch)
}

func extractFirstUserText(messages []json.RawMessage) string {
	for _, raw := range messages {
		var msg struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil || msg.Role != "user" {
			continue
		}
		switch v := msg.Content.(type) {
		case string:
			return v
		case []any:
			for _, item := range v {
				if m, ok := item.(map[string]any); ok {
					if m["type"] == "text" {
						if t, ok := m["text"].(string); ok {
							return t
						}
					}
				}
			}
		}
	}
	return ""
}

func sampleChars(text string, indices []int) string {
	runes := []rune(text)
	result := make([]rune, len(indices))
	for i, idx := range indices {
		if idx < len(runes) {
			result[i] = runes[idx]
		} else {
			result[i] = '0'
		}
	}
	return string(result)
}

func sha256hex(input string) string {
	h := sha256.Sum256([]byte(input))
	return fmt.Sprintf("%x", h)
}

// ── tokenManager (private) ───────────────────────────────────────────────

// tokenManager handles the OAuth token lifecycle.
// Private — callers interact with ClaudeOAuth, not tokenManager directly.
type tokenManager struct {
	mu sync.Mutex

	creds *types.Credentials

	// validating is true only during Connect()'s validation window: creds have
	// been set in-memory (e.g. from a fresh keychain login) but not yet
	// persisted to disk. While true, disk reads must NOT overwrite creds — the
	// in-memory value is what's being validated. Cleared once Connect either
	// persists (success) or clears creds (failure).
	//
	// This replaces an earlier (broken) heuristic that compared ExpiresAt
	// between disk and memory to decide which was "newer". That comparison is
	// meaningless across DIFFERENT accounts — two unrelated OAuth sessions have
	// unrelated expiry timestamps, so "higher ExpiresAt" does not mean "written
	// more recently". The bug it caused: switching to a new Claude account in
	// one harness instance, while an older instance still held the old
	// account's creds in memory with a numerically LARGER ExpiresAt, made the
	// old instance permanently ignore the new disk creds — every request kept
	// using (and trying to refresh) the old, now-invalid account.
	//
	// The fix: disk is ALWAYS the source of truth, period — except inside this
	// explicit validation window, which is the only legitimate reason memory
	// should temporarily win.
	validating bool
}

func newTokenManager() *tokenManager {
	tm := &tokenManager{}
	// Load from credentials.json at startup.
	// A failing store at construction leaves no credentials loaded; every
	// ResolveCredentials re-reads (loadCredentialsFromSources) and reports the
	// failure then, so nothing is lost for good.
	if cred, ok, err := config.GetCredentialsManager().Credential("claude-oauth"); err == nil && ok && cred.AccessToken != "" {
		creds := types.OAuthCredentials(cred.AccessToken, cred.RefreshToken, cred.ExpiresAt, cred.SubscriptionType)
		tm.creds = &creds
	}
	return tm
}

// getValidToken returns a valid access token, refreshing if necessary.
// It retries the refresh up to 3 times with exponential backoff to handle
// transient network errors.
//
// Disk (~/.harness/credentials.json) is ALWAYS the source of truth and is
// re-read on every call — except during Connect()'s validation window
// (tm.validating), when the in-memory creds being validated must not be
// clobbered by whatever unrelated account is currently on disk. This makes
// switching accounts across multiple harness instances work correctly: as
// soon as one instance persists new creds, every other instance picks them up
// on its very next call, unconditionally.
//
// The fast path (token still valid) never takes the cross-process file lock
// — only reads, which are atomic at the OS level and would otherwise add
// needless latency to every single LLM call. The lock is only acquired once
// we've determined a refresh is actually needed — see the refresh loop below.
func (tm *tokenManager) getValidToken() (string, error) {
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

	// Token is expired — refresh. Anthropic refresh tokens are SINGLE-USE: if
	// another harness process is refreshing this same account at the same
	// moment, both would read the same refresh_token and try to redeem it —
	// only one succeeds, the other gets a permanent invalid_grant.
	// UpdateCredential serializes ONE re-check-then-refresh-then-persist
	// attempt, atomically and under a SINGLE lock acquisition it owns
	// internally — see its doc comment for why the lock is never handed to us
	// directly: whoever gets it either finds a fresh token already written by
	// another process (and just uses it, no write) or is the one that
	// actually calls the provider and persists the result — never both, and
	// never a second, re-entrant lock acquisition from inside the callback.
	//
	// Retry/backoff lives OUT here, around the call — NOT inside it. Each
	// UpdateCredential call takes and releases the lock once, so its hold time
	// is one bounded refresh (≤30s via oauthRefreshClient), never the
	// multi-second backoff sleeps. Holding the lock across sleeps was the
	// original bug: a refresh whose hold exceeded staleFileLockAge let another
	// process reclaim the lock as "abandoned" and redeem the same token
	// concurrently. Releasing between attempts also lets a peer make progress
	// instead of blocking on our sleep.
	const maxAttempts = 3
	backoff := time.Second
	var accessToken string
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(backoff) // nobody holds the lock while we wait
			backoff *= 2
		}

		permanent := false
		updateErr := config.GetCredentialsManager().UpdateCredential("claude-oauth",
			func(cur config.ProviderCredential, ok bool) (config.ProviderCredential, bool, error) {
				// Re-check with the freshest disk state — another process may
				// have refreshed while we waited for the lock or slept through
				// a backoff. If so, use it and skip the refresh entirely: this
				// is the safety net that prevents a double redemption.
				if !tm.validating && ok && cur.ExpiresAt > time.Now().UnixMilli()+expiryBufferMs {
					accessToken = cur.AccessToken
					synced := credFromDisk(cur)
					tm.creds = &synced
					return cur, false, nil
				}
				refreshed, err := tm.refresh(tm.creds.RefreshToken)
				if err != nil {
					lastErr = err
					// Auth errors (invalid_grant, revoked, 401, 403) are
					// permanent — no point retrying, and retrying a single-use
					// token that was actually consumed only muddies diagnosis.
					permanent = isAuthError(err)
					return cur, false, err
				}
				tm.creds = refreshed
				accessToken = refreshed.AccessToken
				return oauthProviderCredential(refreshed), true, nil
			})
		if updateErr != nil && !permanent {
			return "", fmt.Errorf("token refresh: %w", updateErr)
		}
		if accessToken != "" {
			return accessToken, nil
		}
		if permanent {
			break // don't retry a permanent auth failure
		}
		// network/timeout error — loop, releasing the lock during the backoff
	}

	// Surface the real error so it's diagnosable (not just "session expired").
	return "", fmt.Errorf("token refresh failed (run 'harness connect claude-oauth' to re-authenticate): %w", lastErr)
}

// syncFromDisk unconditionally overwrites tm.creds with whatever is currently
// persisted in credentials.json. Caller holds tm.mu. A no-op if there is no
// disk entry (e.g. never connected) — in that case the in-memory value stands.
func (tm *tokenManager) syncFromDisk() {
	cred, ok, err := config.GetCredentialsManager().Credential("claude-oauth")
	if err != nil || !ok || cred.AccessToken == "" {
		// err: the store did not answer — keep the last known in-memory
		// credentials (never treat it as disconnected); a refresh that then
		// needs the store reports the failure through UpdateCredential.
		return
	}
	synced := credFromDisk(cred)
	tm.creds = &synced
}

// credFromDisk converts the on-disk credential shape to the provider-facing
// types.Credentials shape. The inverse of oauthProviderCredential.
func credFromDisk(cred config.ProviderCredential) types.Credentials {
	return types.OAuthCredentials(cred.AccessToken, cred.RefreshToken, cred.ExpiresAt, cred.SubscriptionType)
}

// isAuthError reports whether a refresh error is an authentication failure
// (401/403) vs a transient network/server error worth retrying.
func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	// HTTP 400 with invalid_grant is permanent (bad/expired/already-used refresh
	// token). HTTP 401/403 are also auth failures. All three must abort the retry
	// loop immediately — there is no point retrying a credential error.
	return strings.Contains(s, "HTTP 400") ||
		strings.Contains(s, "HTTP 401") ||
		strings.Contains(s, "HTTP 403") ||
		strings.Contains(s, "invalid_grant") ||
		strings.Contains(s, "token_expired") ||
		strings.Contains(s, "revoked")
}

func (tm *tokenManager) refresh(refreshToken string) (*types.Credentials, error) {
	payload, _ := json.Marshal(map[string]string{
		"grant_type":    "refresh_token",
		"client_id":     oauthClientID,
		"refresh_token": refreshToken,
	})

	// Single bounded request to the one live endpoint (see oauthTokenURL /
	// oauthRefreshClient). No multi-endpoint fallback: with a single-use refresh
	// token, a retry against a second endpoint after the first may have already
	// redeemed it is a double-redeem, not resilience.
	resp, err := oauthRefreshClient.Post(oauthTokenURL, "application/json", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("refresh request (%s): %w", oauthTokenURL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("refresh HTTP %d (%s): %s", resp.StatusCode, oauthTokenURL, string(body))
	}

	var result struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.AccessToken == "" {
		return nil, fmt.Errorf("parse refresh response: %w", err)
	}
	expiresIn := result.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 36000
	}
	newRefresh := result.RefreshToken
	if newRefresh == "" {
		newRefresh = refreshToken
	}
	return &types.Credentials{
		Type:             types.CredTypeOAuth,
		AccessToken:      result.AccessToken,
		RefreshToken:     newRefresh,
		ExpiresAt:        time.Now().UnixMilli() + int64(expiresIn)*1000,
		SubscriptionType: tm.creds.SubscriptionType,
	}, nil
}

// ── Credential persistence ───────────────────────────────────────────────

func persistOAuthCreds(creds *types.Credentials) {
	_ = config.GetCredentialsManager().SetCredential("claude-oauth", oauthProviderCredential(creds))
}

// oauthProviderCredential converts the provider-facing types.Credentials shape
// to the on-disk shape. The inverse of credFromDisk.
func oauthProviderCredential(creds *types.Credentials) config.ProviderCredential {
	return config.ProviderCredential{
		Type:             "oauth",
		AccessToken:      creds.AccessToken,
		RefreshToken:     creds.RefreshToken,
		ExpiresAt:        creds.ExpiresAt,
		SubscriptionType: creds.SubscriptionType,
	}
}

// ── Utilities ────────────────────────────────────────────────────────────

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
