// Package client is the single, typed HTTP/SSE client for harness's internal
// API (server). Every frontend (TUI, Telegram, the CLI's one-shot
// `-p` prompt, and any future one) is a thin frontend over the same backend —
// this is the one client they all share, instead of each reimplementing the
// same request/decode/stream boilerplate.
//
// It is a real SDK over the API: every method returns a decoded Go value (see
// types.go / event.go), never a raw []byte or map[string]any. Callers get a
// []Session, a *Status, a typed Event stream — decoding is done here, once,
// against wire types that match the server's, so no frontend re-invents it and
// no two of them drift.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gurcuff91/harness/types"
)

// Client is a typed HTTP/SSE client for the harness internal API
// (server). One instance per connection to a running server
// (typically the in-process server a frontend starts on a loopback port via
// startInternalServer).
type Client struct {
	baseURL string
	http    *http.Client
	secret  string // sent as X-Harness-Sec on every request (WithSecret)
	// ctx is the PARENT context every request this client makes derives
	// from — do()/decode() use it directly; Ask/AskWithImages layer their
	// own timeout on top of it via context.WithTimeout (see askCtx). Never
	// nil (New defaults it to context.Background()). Setting it via
	// WithContext lets a caller that already owns a cancellable context
	// (e.g. an agent turn's ctx, cancelled by Session.Stop()) make EVERY
	// request this client issues — including ones with no per-call timeout
	// of their own, like CreateSession/ResumeSession/GetSettings — actually
	// respect that cancellation, instead of hanging forever against an
	// unresponsive server no per-call timeout was guarding.
	ctx context.Context
}

// Option configures a Client at construction time. See New.
type Option func(*Client)

// WithContext sets the parent context every request this client makes
// derives from (default: context.Background(), i.e. no cancellation/
// deadline beyond whatever a specific call already applies). Pass the
// caller's own long-lived, cancellable context — e.g. an agent turn's ctx —
// so cancelling IT (Session.Stop()) also cancels any in-flight request this
// client is making, even ones with no timeout of their own.
func WithContext(ctx context.Context) Option {
	return func(c *Client) { c.ctx = ctx }
}

// WithSecret makes the client send secret (the server's WithSecret /
// ServerOptions.Secret / `harness serve --secret`) in the X-Harness-Sec header
// of EVERY request it makes: the JSON calls, the event streams, the provider
// proxy and the session export/import alike. Without TLS the secret travels in
// the clear: use an https:// address when the server is not on this machine.
func WithSecret(secret string) Option {
	return func(c *Client) { c.secret = secret }
}

// secretTransport adds the secret header to every request of the wrapped
// frontend — one place, so no call (present or future) can forget it.
type secretTransport struct {
	base   http.RoundTripper
	secret string
}

func (t secretTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("X-Harness-Sec", t.secret)
	return t.base.RoundTrip(req)
}

// New creates a client for the given server target. Accepts either a bare
// address ("127.0.0.1:8080", assumed http://) or a full URL with scheme
// ("http://127.0.0.1:8080", "https://harness.example.com") — what a
// user-supplied --addr carries — so both forms just work without the caller
// normalizing them.
func New(addr string, opts ...Option) *Client {
	base := addr
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	c := &Client{
		baseURL: base,
		http:    &http.Client{},
		ctx:     context.Background(),
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.secret != "" {
		base := c.http.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		c.http.Transport = secretTransport{base: base, secret: c.secret}
	}
	return c
}

// do sends one request bound to c.ctx (context.Background() unless
// WithContext was passed to New) and returns the raw response body. Thin
// wrapper over doCtx for the ~40 existing call sites that don't need a
// caller-supplied timeout beyond whatever c.ctx itself carries.
func (c *Client) do(method, path string, body any) ([]byte, error) {
	return c.doCtx(c.ctx, method, path, body)
}

// doCtx is the real frontend primitive: sends one request bound to ctx and
// returns the raw response body. A 4xx/5xx status returns the body alongside
// an *Error (see error.go) when the response is harness's standard
// {"error": {"message", "details"}} shape, or a plain error otherwise.
//
// ctx matters for calls that can legitimately take a long time — Ask/
// AskWithImages block until an agent turn finishes, which may run for
// minutes (multi-step ReAct loop). Passing context.WithTimeout there bounds
// the wait without needing a client-wide http.Client.Timeout, which would
// also (incorrectly) cut off the unrelated, long-lived SSE stream.
func (c *Client) doCtx(ctx context.Context, method, path string, body any) ([]byte, error) {
	data, _, err := c.doHeaders(ctx, method, path, body)
	return data, err
}

// doHeaders is doCtx that also returns the response headers, for the few
// endpoints that carry data there (GET /messages' X-Messages-*).
func (c *Client) doHeaders(ctx context.Context, method, path string, body any) ([]byte, http.Header, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal: %w", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, r)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("read: %w", err)
	}
	if resp.StatusCode >= 400 {
		if ae := parseError(data, resp.StatusCode); ae != nil {
			return data, resp.Header, ae
		}
		return data, resp.Header, fmt.Errorf("%s", string(bytes.TrimSpace(data)))
	}
	return data, resp.Header, nil
}

// decode runs do() and unmarshals the successful body into *T. A frontend
// error is returned as-is; a decode error is wrapped.
func decode[T any](c *Client, method, path string, body any) (T, error) {
	return decodeCtx[T](c, c.ctx, method, path, body)
}

// decodeCtx is decode with a caller-supplied context (see doCtx).
func decodeCtx[T any](c *Client, ctx context.Context, method, path string, body any) (T, error) {
	var out T
	data, err := c.doCtx(ctx, method, path, body)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decode %s %s: %w", method, path, err)
	}
	return out, nil
}

// decodeStatus runs an action endpoint that returns {"status": {...}} and
// unwraps the inner Status. Used by connect/disconnect/close/stop/prompt/exec.
func (c *Client) decodeStatus(method, path string, body any) (*Status, error) {
	var env struct {
		Status Status `json:"status"`
	}
	data, err := c.do(method, path, body)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(data, &env)
	return &env.Status, nil
}

// ── Server info ────────────────────────────────────────────────────────────

// GetServerInfo returns the server info document (version, pid, cwd, …).
func (c *Client) GetServerInfo() (*ServerInfo, error) {
	return ptr(decode[ServerInfo](c, "GET", "/api/server", nil))
}

// ── Settings ─────────────────────────────────────────────────────────────

// GetSettings returns the persisted core settings (active model, thinking).
func (c *Client) GetSettings() (*Settings, error) {
	return ptr(decode[Settings](c, "GET", "/api/settings", nil))
}

// PatchSettings partially updates core settings (persists the global default;
// does not touch live sessions). Pass a map with the fields to change; the
// updated Settings is returned.
func (c *Client) PatchSettings(fields map[string]any) (*Settings, error) {
	return ptr(decode[Settings](c, "PATCH", "/api/settings", fields))
}

// ── Providers (live state) ───────────────────────────────────────────────

// GetProviders returns all registered providers and their live activation state.
func (c *Client) GetProviders() ([]Provider, error) {
	return decode[[]Provider](c, "GET", "/api/providers", nil)
}

// ConnectProvider connects an api-key (or credential-less) provider. Pass an
// empty apiKey for auto-detected providers (e.g. ollama).
func (c *Client) ConnectProvider(name, apiKey string) (*Status, error) {
	body := map[string]any{}
	if apiKey != "" {
		body["api_key"] = apiKey
	}
	return c.decodeStatus("POST", "/api/providers/"+name+"/connect", body)
}

// ConnectProviderWithCreds sends full OAuth credentials to connect a
// subscription provider. Every OAuth-relevant field travels — including the
// optional account_id (codex-oauth's per-request header id) and
// subscription_type: dropping any one of them server-side would make the
// provider's own Connect() validation fail with a misleading "missing field"
// even though the login flow extracted it successfully.
func (c *Client) ConnectProviderWithCreds(name string, creds *types.Credentials) (*Status, error) {
	return c.decodeStatus("POST", "/api/providers/"+name+"/connect", map[string]any{
		"access_token":      creds.AccessToken,
		"refresh_token":     creds.RefreshToken,
		"expires_at":        creds.ExpiresAt,
		"subscription_type": creds.SubscriptionType,
		"account_id":        creds.AccountID,
	})
}

// DisconnectProvider disconnects an active provider.
func (c *Client) DisconnectProvider(name string) (*Status, error) {
	return c.decodeStatus("POST", "/api/providers/"+name+"/disconnect", nil)
}

// ProviderQuota returns a provider's subscription usage (GET
// /api/providers/{name}/quota) — windows with used_percent and resets_at, a
// dollar balance where the provider meters one. The server caches it for 60 s;
// refresh asks the provider again (at most once every 5 s). Stale is set when
// the provider could not be read and this is the last good reading. A
// 404/409/502 comes back as an *Error.
func (c *Client) ProviderQuota(name string, refresh bool) (*types.Quota, error) {
	path := "/api/providers/" + url.PathEscape(name) + "/quota"
	if refresh {
		path += "?refresh=true"
	}
	return ptr(decode[types.Quota](c, "GET", path, nil))
}

// ── Native OAuth (PKCE) login ────────────────────────────────────────────

// OAuthStart is the whole answer of a login's start (see StartOAuthFlow).
type OAuthStart struct {
	AuthURL      string `json:"auth_url"`
	VerifierCode string `json:"verifier_code"`
	// UserCode is the code the person confirms in the browser (device_code).
	UserCode string `json:"user_code,omitempty"`
	// Flow: "paste_code" (paste back the code the page shows) or "device_code"
	// (confirm UserCode; nothing is pasted, ExchangeOAuth waits for the
	// approval and its exchangeCode is ignored). Empty from an older server:
	// read it as "paste_code".
	Flow string `json:"flow,omitempty"`
}

// StartOAuthFlow begins a provider's login and answers the whole start: what
// StartOAuth returns plus the flow kind and, for a device-code flow, the code
// the person confirms.
func (c *Client) StartOAuthFlow(provider string) (*OAuthStart, error) {
	return decode[*OAuthStart](c, "POST", "/api/oauth/"+provider, map[string]any{})
}

// StartOAuth begins a provider's native OAuth PKCE flow: returns the URL the
// caller must open in a browser (this client never opens one itself — see
// internal/browseropen for CLI/TUI's shared helper) and the PKCE verifier
// the caller MUST hold onto and pass back to ExchangeOAuth. The server is
// stateless between the two calls: losing verifierCode means the login has
// to restart from StartOAuth.
func (c *Client) StartOAuth(provider string) (authURL, verifierCode string, err error) {
	data, err := c.do("POST", "/api/oauth/"+provider, map[string]any{})
	if err != nil {
		return "", "", err
	}
	var out struct {
		AuthURL      string `json:"auth_url"`
		VerifierCode string `json:"verifier_code"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", "", fmt.Errorf("decode StartOAuth response: %w", err)
	}
	return out.AuthURL, out.VerifierCode, nil
}

// ExchangeOAuth swaps the user-pasted authorization code for credentials,
// using the verifierCode StartOAuth returned. Returns raw credentials only
// — the caller is still responsible for a SEPARATE call to
// ConnectProviderWithCreds to persist them (this mirrors RunConnect's
// existing two-step shape: OAuth login, then Connect).
func (c *Client) ExchangeOAuth(provider, exchangeCode, verifierCode string) (*types.Credentials, error) {
	data, err := c.do("POST", "/api/oauth/"+provider, map[string]any{
		"exchange_code": exchangeCode,
		"verifier_code": verifierCode,
	})
	if err != nil {
		return nil, err
	}
	var creds types.Credentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, fmt.Errorf("decode ExchangeOAuth response: %w", err)
	}
	return &creds, nil
}

// ── Models ───────────────────────────────────────────────────────────────

// ListModels returns every model of every active provider, with metadata.
func (c *Client) ListModels() ([]Model, error) {
	return decode[[]Model](c, "GET", "/api/models", nil)
}

// ListProviderModels is ListModels restricted to one provider — and, unlike the
// unfiltered call (where a failing provider just contributes nothing), it says
// what is wrong with it: an *Error with status 404 (unknown provider), 409 (not
// connected) or 502 (its model fetch failed, with the provider's own message).
func (c *Client) ListProviderModels(provider string) ([]Model, error) {
	return decode[[]Model](c, "GET", "/api/models?provider="+url.QueryEscape(provider), nil)
}

// GetModel returns one model's listing — metadata, pricing, provenance
// (Sources) and the dialect of its provider's native API. provider and id are
// the provider slug and the provider-local model id ("id" of ListModels, which
// may contain slashes or colons). A 404/409/502 comes back as an *Error.
func (c *Client) GetModel(provider, id string) (*Model, error) {
	return ptr(decode[Model](c, "GET", "/api/models/"+url.PathEscape(provider)+"/"+escapeModelID(id), nil))
}

// escapeModelID path-escapes each segment of a model id but keeps its slashes.
func escapeModelID(id string) string {
	parts := strings.Split(id, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// ── MCP servers ──────────────────────────────────────────────────────────

// GetMCPServers returns the whole MCP-server collection, keyed by name.
func (c *Client) GetMCPServers() (map[string]MCPServer, error) {
	return decode[map[string]MCPServer](c, "GET", "/api/settings/mcp", nil)
}

// PutMCPServer stores (or replaces) one MCP server.
func (c *Client) PutMCPServer(name string, srv MCPServer) (*MCPServer, error) {
	return ptr(decode[MCPServer](c, "PUT", "/api/settings/mcp/"+name, srv))
}

// DeleteMCPServer removes one MCP server.
func (c *Client) DeleteMCPServer(name string) (*Status, error) {
	return c.decodeStatus("DELETE", "/api/settings/mcp/"+name, nil)
}

// GetMCPStatus returns the live connection status of configured MCP servers.
func (c *Client) GetMCPStatus() ([]MCPStatus, error) {
	return decode[[]MCPStatus](c, "GET", "/api/mcp/status", nil)
}

// ── Custom providers ─────────────────────────────────────────────────────

// GetCustomProviders returns the whole custom-provider collection, keyed by
// name.
func (c *Client) GetCustomProviders() (map[string]CustomProvider, error) {
	return decode[map[string]CustomProvider](c, "GET", "/api/settings/provider", nil)
}

// PutCustomProvider stores (or replaces) one custom provider.
func (c *Client) PutCustomProvider(name string, p CustomProvider) (*CustomProvider, error) {
	return ptr(decode[CustomProvider](c, "PUT", "/api/settings/provider/"+name, p))
}

// ReloadCustomProviders applies settings.json's "provider" collection live on
// the server (POST /api/settings/provider/reload) — e.g. right after
// PutCustomProvider/DeleteCustomProvider, so the change takes effect without
// a restart. Status.Code is "reloaded", or "reloaded_with_conflicts" with
// Status.Message listing entries skipped because a provider registered from
// code already uses their name.
func (c *Client) ReloadCustomProviders() (*Status, error) {
	return c.decodeStatus("POST", "/api/settings/provider/reload", nil)
}

// DeleteCustomProvider removes one custom provider.
func (c *Client) DeleteCustomProvider(name string) (*Status, error) {
	return c.decodeStatus("DELETE", "/api/settings/provider/"+name, nil)
}

// ── Memories ─────────────────────────────────────────────────────────────

// GetMemories queries GET /api/memories with a raw, already-encoded query
// string (cwd, query, include_content, skip, limit) — pass "" for no filter.
// SearchMemories is the typed equivalent.
func (c *Client) GetMemories(rawQuery string) (*MemorySearchResult, error) {
	path := "/api/memories"
	if rawQuery != "" {
		path += "?" + rawQuery
	}
	return ptr(decode[MemorySearchResult](c, "GET", path, nil))
}

// SearchMemories lists or full-text searches memories (GET /api/memories)
// with typed parameters — see MemoryQuery for each filter.
func (c *Client) SearchMemories(q MemoryQuery) (*MemorySearchResult, error) {
	v := url.Values{}
	if q.CWD != "" {
		v.Set("cwd", q.CWD)
	}
	if q.Query != "" {
		v.Set("query", q.Query)
	}
	if q.WithoutContent {
		v.Set("include_content", "false")
	}
	if q.Skip > 0 {
		v.Set("skip", fmt.Sprint(q.Skip))
	}
	if q.Limit > 0 {
		v.Set("limit", fmt.Sprint(q.Limit))
	}
	return c.GetMemories(v.Encode())
}

// memoryPath builds /api/memories/{slug}?cwd=… — slug path-escaped, cwd a
// project path or MemoryGlobalCWD.
func memoryPath(cwd, slug string) string {
	return "/api/memories/" + url.PathEscape(slug) + "?" + url.Values{"cwd": {cwd}}.Encode()
}

// GetMemory returns one memory by scope + slug (GET /api/memories/{slug}).
// cwd is the project path, or MemoryGlobalCWD for a global memory. A missing
// memory is a 404 *Error.
func (c *Client) GetMemory(cwd, slug string) (*Memory, error) {
	return ptr(decode[Memory](c, "GET", memoryPath(cwd, slug), nil))
}

// PutMemory creates or replaces one memory (PUT /api/memories/{slug}) — an
// upsert by scope + slug, like the agent's MemoWrite. cwd is the project
// path, or MemoryGlobalCWD for a global memory. Returns the stored memory.
func (c *Client) PutMemory(cwd, slug, content string) (*Memory, error) {
	return ptr(decode[Memory](c, "PUT", memoryPath(cwd, slug), map[string]string{"content": content}))
}

// DeleteMemory removes one memory (DELETE /api/memories/{slug}). cwd is the
// project path, or MemoryGlobalCWD for a global memory. A missing memory is a
// 404 *Error.
func (c *Client) DeleteMemory(cwd, slug string) (*Status, error) {
	return c.decodeStatus("DELETE", memoryPath(cwd, slug), nil)
}

// ── Schedules (read-only) ────────────────────────────────────────────────

// GetSchedules returns the configured cron-scheduled prompts. A non-empty
// owner filters to the schedules owned by that session (the ones that fire
// in it); pass "" for the full (operator) view.
func (c *Client) GetSchedules(owner string) ([]Schedule, error) {
	path := "/api/schedules"
	if owner != "" {
		path += "?owner=" + url.QueryEscape(owner)
	}
	return decode[[]Schedule](c, "GET", path, nil)
}

// ── Sessions ─────────────────────────────────────────────────────────────

// SessionOption configures a CreateSession/ResumeSession call.
type SessionOption func(*sessionOptions)

type sessionOptions struct {
	profiles   *[]string // nil = not passed (unchanged); empty = remove all
	directives []string
	channels   []types.InputChannel
}

// SessionWithChannels makes the session listen to these external conversations
// while it is open (e.g. {Type: "slack", Ref: "C0123"} or a channel name).
// Never persisted: pass them on every Create/ResumeSession that should listen.
// A conversation another live session listens to is a 409; an unknown type or
// an unresolvable ref a 400.
func SessionWithChannels(chs ...types.InputChannel) SessionOption {
	return func(o *sessionOptions) { o.channels = append(o.channels, chs...) }
}

// SessionWithEnabledProfiles binds the session to the agent's registered profiles by name
// (profiles.Profile — e.g. "slack"): their directives and tools apply to it,
// and the binding is persisted, so every later open of the session — by any
// client, with or without options — gets them again. The names REPLACE the
// session's binding (on Resume and Fork too): not passing the option leaves it
// unchanged, and passing it with no names removes every profile. An unknown
// name is a 400 error.
func SessionWithEnabledProfiles(names ...string) SessionOption {
	return func(o *sessionOptions) {
		n := append([]string{}, names...)
		o.profiles = &n
	}
}

// SessionWithDirectives adds instruction text to THIS session's system prompt
// only (the agent's SessionWithDirectives): text particular to one session,
// after the agent's and the enabled profiles'. Not stored: pass it again on every
// Create/Resume/Fork that should carry it. On ResumeSession it is ignored when
// the session is already open.
func SessionWithDirectives(directives ...string) SessionOption {
	return func(o *sessionOptions) { o.directives = append(o.directives, directives...) }
}

func applyClientSessionOptions(opts []SessionOption) sessionOptions {
	var o sessionOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// CreateSession opens a new session and returns it.
// name is optional — pass "" for the default "New Session <date>" naming.
func (c *Client) CreateSession(model, cwd, name string, opts ...SessionOption) (*Session, error) {
	o := applyClientSessionOptions(opts)
	body := map[string]any{"model": model, "cwd": cwd}
	if name != "" {
		body["name"] = name
	}
	if o.profiles != nil {
		body["profiles"] = *o.profiles
	}
	if len(o.directives) > 0 {
		body["directives"] = o.directives
	}
	if len(o.channels) > 0 {
		body["channels"] = o.channels
	}
	return ptr(decode[Session](c, "POST", "/api/sessions", body))
}

// ListSessions lists sessions, optionally filtered by cwd ("" = all cwds).
func (c *Client) ListSessions(cwd string) ([]Session, error) {
	path := "/api/sessions"
	if cwd != "" {
		path += "?cwd=" + url.QueryEscape(cwd)
	}
	return decode[[]Session](c, "GET", path, nil)
}

// GetSession returns one session's metadata (model, thinking, stats, …).
func (c *Client) GetSession(id string) (*Session, error) {
	return ptr(decode[Session](c, "GET", "/api/sessions/"+id, nil))
}

// DeleteSession deletes a session permanently (204 No Content on success).
func (c *Client) DeleteSession(id string) error {
	_, err := c.do("DELETE", "/api/sessions/"+id, nil)
	return err
}

// CloseSession flushes and closes an active session.
func (c *Client) CloseSession(id string) (*Status, error) {
	return c.decodeStatus("POST", "/api/sessions/"+id+"/close", nil)
}

// ForkSession creates a new session that is an exact copy of id at this moment.
// Returns the forked session's metadata (new ID, fresh timestamps, same history).
func (c *Client) ForkSession(id string, opts ...SessionOption) (*Session, error) {
	o := applyClientSessionOptions(opts)
	var body any
	if len(o.channels) > 0 || o.profiles != nil || len(o.directives) > 0 {
		m := map[string]any{}
		if len(o.channels) > 0 {
			m["channels"] = o.channels
		}
		if o.profiles != nil {
			m["profiles"] = *o.profiles
		}
		if len(o.directives) > 0 {
			m["directives"] = o.directives
		}
		body = m
	}
	s, err := decode[Session](c, "POST", "/api/sessions/"+id+"/fork", body)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// ExportSession streams session id as a JSONL export (GET
// /api/sessions/{id}/export: a header line, then every message) into w, and
// returns the file name the server proposes for it
// ("<name>-<id8>.export.jsonl") and how many bytes were written. The session
// may be open or closed. A missing session is an *Error with status 404.
func (c *Client) ExportSession(id string, w io.Writer) (filename string, n int64, err error) {
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, c.baseURL+"/api/sessions/"+url.PathEscape(id)+"/export", nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if ae := parseError(data, resp.StatusCode); ae != nil {
			return "", 0, ae
		}
		return "", 0, fmt.Errorf("export: HTTP %d", resp.StatusCode)
	}
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil {
		filename = params["filename"]
	}
	n, err = io.Copy(w, resp.Body)
	return filename, n, err
}

// ImportSession uploads a session export read from r (POST
// /api/sessions/import) and returns the NEW session it was opened as — the
// same conversation under a new id; nothing existing is touched. cwd is the
// project the new session belongs to ("" = the exported session's);
// SessionWithChannels binds it to channels (none are inherited). An invalid export is
// an *Error with status 400, one over the server's limit (1 GiB by default)
// 413.
func (c *Client) ImportSession(r io.Reader, cwd string, opts ...SessionOption) (*Session, error) {
	o := applyClientSessionOptions(opts)
	q := url.Values{}
	if cwd != "" {
		q.Set("cwd", cwd)
	}
	for _, ch := range o.channels {
		q.Add("channel", ch.Type+":"+ch.Ref)
	}
	u := c.baseURL + "/api/sessions/import"
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(c.ctx, http.MethodPost, u, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	if resp.StatusCode >= 400 {
		if ae := parseError(data, resp.StatusCode); ae != nil {
			return nil, ae
		}
		return nil, fmt.Errorf("import: HTTP %d", resp.StatusCode)
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("import: decode: %w", err)
	}
	return &s, nil
}

// ResumeSession reopens an existing session by id. It is idempotent: a session
// that is already active is returned as it is. Session.Resumed tells the two
// apart (true: this call opened it) — check it before CloseSession on a session
// you only resumed to talk to, so you never close one somebody else has open.
func (c *Client) ResumeSession(id string, opts ...SessionOption) (*Session, error) {
	o := applyClientSessionOptions(opts)
	var body any
	if o.profiles != nil || len(o.directives) > 0 || len(o.channels) > 0 {
		m := map[string]any{}
		if o.profiles != nil {
			m["profiles"] = *o.profiles
		}
		if len(o.directives) > 0 {
			m["directives"] = o.directives
		}
		if len(o.channels) > 0 {
			m["channels"] = o.channels
		}
		body = m
	}
	return ptr(decode[Session](c, "POST", "/api/sessions/"+id+"/resume", body))
}

// StopSession interrupts any in-flight work on a session.
func (c *Client) StopSession(id string) (*Status, error) {
	return c.decodeStatus("POST", "/api/sessions/"+id+"/stop", nil)
}

// PromptOption configures a SendPrompt/SendPromptWithImages/Ask call.
type PromptOption func(map[string]any)

// OriginAttr is one named attribute of a prompt's origin.
type OriginAttr struct{ Name, Value string }

// Attr builds an OriginAttr: PromptWithOrigin("kaiban", Attr("id", "gus@kaiban.io")).
func Attr(name, value string) OriginAttr { return OriginAttr{Name: name, Value: value} }

// PromptWithOrigin says where the prompt came from: a kind — a plain word, a
// frontend's name ("acp"), your own ("kaiban"), or "user" (the default) — and
// named attributes for the rest. Stored with the message, echoed on the
// session's received_prompt / follow_up_start events (Event.Origin,
// Event.OriginAttrs), and what the model reads as the prompt's
// <origin type="<kind>" k="v"…> envelope. An empty kind keeps the default.
func PromptWithOrigin(kind string, attrs ...OriginAttr) PromptOption {
	return func(body map[string]any) {
		if kind == "" {
			return
		}
		body["origin"] = kind
		if len(attrs) > 0 {
			m := make(map[string]string, len(attrs))
			for _, a := range attrs {
				if a.Name != "" && a.Value != "" {
					m[a.Name] = a.Value
				}
			}
			if len(m) > 0 {
				body["origin_attrs"] = m
			}
		}
	}
}

func promptBody(text string, images []types.ImageData, opts []PromptOption) map[string]any {
	body := map[string]any{"text": text}
	if len(images) > 0 {
		body["images"] = images
	}
	for _, o := range opts {
		if o != nil {
			o(body)
		}
	}
	return body
}

// SendPrompt submits a user prompt to a session. The returned Status.Code is
// "started" (processing now) or "queued" (session was busy).
func (c *Client) SendPrompt(sessionID, text string, opts ...PromptOption) (*Status, error) {
	return c.decodeStatus("POST", "/api/sessions/"+sessionID+"/prompt", promptBody(text, nil, opts))
}

// Ask sends a prompt and blocks until the agent's turn completes, returning
// the final assistant text. This is the synchronous counterpart to SendPrompt.
// Errors (4xx/5xx) are returned as *Error with the standard {"error":{"message"}}
// shape — same as every other method in this client.
//
// timeout bounds how long Ask waits for the turn to finish (a multi-step
// ReAct loop can legitimately run for minutes); pass 0 for no timeout
// (waits as long as the server does). This is scoped to the single request
// via context, not the client's shared http.Client, so it never affects
// unrelated calls (in particular the long-lived SSE stream).
func (c *Client) Ask(sessionID, text string, timeout time.Duration, opts ...PromptOption) (string, error) {
	return c.askCtx(timeout, sessionID, promptBody(text, nil, opts))
}

// AskWithImages is Ask with one or more images attached (base64, decoded by
// the server). The server validates that the session's model supports vision.
func (c *Client) AskWithImages(sessionID, text string, images []types.ImageData, timeout time.Duration, opts ...PromptOption) (string, error) {
	return c.askCtx(timeout, sessionID, promptBody(text, images, opts))
}

// askCtx is the shared implementation behind Ask/AskWithImages. It owns the
// timeout's full lifecycle: builds the context, defers its cancel right here
// (releasing the internal timer as soon as the request returns, not waiting
// for the deadline), and never leaks the CancelFunc to the caller.
func (c *Client) askCtx(timeout time.Duration, sessionID string, body any) (string, error) {
	ctx := c.ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	resp, err := decodeCtx[struct {
		Text string `json:"text"`
	}](c, ctx, "POST", "/api/sessions/"+sessionID+"/ask", body)
	if err != nil {
		return "", err
	}
	return resp.Text, nil
}

// SendPromptWithImages submits a prompt carrying one or more images (base64).
// The server validates that the session's model supports vision.
func (c *Client) SendPromptWithImages(sessionID, text string, images []types.ImageData, opts ...PromptOption) (*Status, error) {
	return c.decodeStatus("POST", "/api/sessions/"+sessionID+"/prompt", promptBody(text, images, opts))
}

// GetSessionContext returns the token-usage breakdown for an active session's
// context window, estimated per component (system prompt, tools, conversation).
func (c *Client) GetSessionContext(sessionID string) (*ContextBreakdown, error) {
	return ptr(decode[ContextBreakdown](c, "GET", "/api/sessions/"+sessionID+"/context", nil))
}

// GetMessageImage fetches the n-th image (0-based, in message order) of the
// message at absolute history index — e.g. the MessageIndex + Images of a
// received_prompt/follow_up_start event — returning its raw bytes and MIME
// type. Works for active and persisted sessions.
func (c *Client) GetMessageImage(sessionID string, index, n int) (data []byte, mimeType string, err error) {
	req, err := http.NewRequestWithContext(c.ctx, "GET",
		fmt.Sprintf("%s/api/sessions/%s/messages/%d/images/%d", c.baseURL, url.PathEscape(sessionID), index, n), nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read: %w", err)
	}
	if resp.StatusCode >= 400 {
		if ae := parseError(data, resp.StatusCode); ae != nil {
			return nil, "", ae
		}
		return nil, "", fmt.Errorf("%s", strings.TrimSpace(string(data)))
	}
	return data, resp.Header.Get("Content-Type"), nil
}

// GetSystemPrompt returns the full system prompt an active session sends to
// the provider (GET /api/sessions/{id}/sysprompt) — base prompt, skills,
// project context and every directive, including the session's own
// (SessionWithDirectives) — as the raw markdown text.
func (c *Client) GetSystemPrompt(sessionID string) (string, error) {
	data, err := c.do("GET", "/api/sessions/"+sessionID+"/sysprompt", nil)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// GetSessionInfo returns the consolidated session-info snapshot for an active
// session: server version, full session metadata, runtime state (busy, queue
// depth), and environment counts (MCP connected, schedule count). Single
// round-trip replacing the three-to-four calls each frontend previously made
// to assemble the same picture.
func (c *Client) GetSessionInfo(sessionID string) (*SessionInfo, error) {
	return ptr(decode[SessionInfo](c, "GET", "/api/sessions/"+sessionID+"/info", nil))
}

// GetMessages returns a session's full message history in the neutral
// types.Message format (the same shape the live stream produces).
func (c *Client) GetMessages(sessionID string) ([]types.Message, error) {
	return decode[[]types.Message](c, "GET", "/api/sessions/"+sessionID+"/messages", nil)
}

// MessagesOptions selects a suffix of a session's history for GetMessagesWith.
// The zero value selects everything. From and Compactions are mutually
// exclusive (the server answers 400 if both are set).
type MessagesOptions struct {
	// From starts at this absolute index of the history (0-based). An index at
	// or past the end returns no messages.
	From int
	// Compactions starts just after the Compactions-th-to-last compaction
	// checkpoint (1 = the last, 2 = the second-to-last, …); with fewer
	// checkpoints than that, the whole history is returned. This is what the
	// TUI uses (2) to render only recent history on resume.
	Compactions int
}

// GetMessagesWith is GetMessages restricted to a window of the history. It also
// returns from — the absolute index of the first message returned, the one the
// image endpoint's {index} counts from — and total, the length of the full
// history. The server never parses the part of a long log it skips, so asking
// for the tail of a huge compacted session is cheap. Works for active and
// persisted sessions.
func (c *Client) GetMessagesWith(sessionID string, opts MessagesOptions) (msgs []types.Message, from, total int, err error) {
	q := url.Values{}
	if opts.From != 0 {
		q.Set("from", strconv.Itoa(opts.From))
	}
	if opts.Compactions != 0 {
		q.Set("compactions", strconv.Itoa(opts.Compactions))
	}
	path := "/api/sessions/" + sessionID + "/messages"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	data, hdr, err := c.doHeaders(c.ctx, "GET", path, nil)
	if err != nil {
		return nil, 0, 0, err
	}
	if err := json.Unmarshal(data, &msgs); err != nil {
		return nil, 0, 0, fmt.Errorf("decode GET %s: %w", path, err)
	}
	from, err = strconv.Atoi(hdr.Get("X-Messages-From"))
	if err != nil {
		return nil, 0, 0, fmt.Errorf("GET %s: bad X-Messages-From header %q", path, hdr.Get("X-Messages-From"))
	}
	total, err = strconv.Atoi(hdr.Get("X-Messages-Total"))
	if err != nil {
		return nil, 0, 0, fmt.Errorf("GET %s: bad X-Messages-Total header %q", path, hdr.Get("X-Messages-Total"))
	}
	return msgs, from, total, nil
}

// ProviderBaseURL returns the root of harness's transparent proxy to a
// provider's NATIVE API: point a vendor SDK's base URL at it (any API key will
// do — harness drops it and applies the provider's own credentials, OAuth
// refresh included).
//
//	anthropic.NewClient(option.WithBaseURL(c.ProviderBaseURL("claude-oauth")), …)
//
// It is the provider's own base URL with the path after it unchanged, so what
// an SDK appends ("/v1/messages", "/chat/completions", "/responses") lands on
// the right endpoint. See ProviderDo for a plain-HTTP call.
func (c *Client) ProviderBaseURL(provider string) string {
	return c.baseURL + "/api/providers/" + url.PathEscape(provider) + "/proxy"
}

// ProviderDo sends one raw request through the provider proxy and returns the
// upstream's response as-is: a 4xx/5xx is the provider's own answer, NOT an
// error here (only a failure to complete the exchange is). path is relative to
// the provider's native base URL ("/v1/messages", "/chat/completions"); body
// may be nil. Set "Accept: text/event-stream" and a streaming body (the
// dialect's own "stream": true) to stream — resp.Body then yields the events
// as they arrive. The caller closes resp.Body; ctx cancels the upstream call.
//
// Authorization and API-key headers in headers are ignored by the server.
// There are deliberately no typed completion methods: the client does not
// know any provider's dialect — it speaks the provider's own.
func (c *Client) ProviderDo(ctx context.Context, provider, method, path string, body []byte, headers http.Header) (*http.Response, error) {
	if path == "" || path[0] != '/' {
		path = "/" + path
	}
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.ProviderBaseURL(provider)+path, r)
	if err != nil {
		return nil, err
	}
	for k, vs := range headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	return resp, nil
}

// GetSessionTools returns the tool definitions (name, description, input
// schema) currently registered for an active session — the exact set sent
// to the provider on the next turn, including any MCP tools and
// SDK-supplied tools alongside the built-ins. Pure introspection, not tied
// to any frontend.
func (c *Client) GetSessionTools(sessionID string) ([]types.ToolDef, error) {
	return decode[[]types.ToolDef](c, "GET", "/api/sessions/"+sessionID+"/tools", nil)
}

// ── Session commands ─────────────────────────────────────────────────────

// ListCommands returns the dynamic command set the session accepts (built-ins
// plus its skills).
func (c *Client) ListCommands(sessionID string) ([]CommandDef, error) {
	return decode[[]CommandDef](c, "GET", "/api/sessions/"+sessionID+"/commands", nil)
}

// ExecCommand runs a session command (e.g. "compact", "model", "thinking") and
// returns its resulting Status.
func (c *Client) ExecCommand(sessionID, command string, params map[string]any) (*Status, error) {
	return c.decodeStatus("POST", "/api/sessions/"+sessionID+"/commands", map[string]any{
		"command": command,
		"params":  params,
	})
}

// ── Events (SSE) ─────────────────────────────────────────────────────────

// StreamEvents opens the session's SSE stream and returns a channel of typed
// events. The channel closes when ctx is cancelled or the server ends the
// stream; see stream.go for the buffer sizing rationale.
func (c *Client) StreamEvents(ctx context.Context, sessionID string) (<-chan Event, error) {
	return c.streamEvents(ctx, sessionID)
}

// ptr adapts a (T, error) decode result into (*T, error): nil pointer on error,
// else the address of the decoded value. Keeps the single-object accessors
// one-liners without a named local on every call.
func ptr[T any](v T, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	return &v, nil
}
