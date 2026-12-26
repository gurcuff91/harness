# `meta-oauth`: a Muse Code subscription as a provider

Status: approved by the owner (2026-12-26). Target v0.147.0. The owner accepted the
terms risk: Meta says the subscription credential is "for use with Muse Code only";
harness signs in as Muse Code does (its public client id), as claude-oauth and
codex-oauth do with theirs.

## 1. What was measured (live, the owner's account, secrets masked)

Muse Code 1.5.5 observed through a local proxy, plus direct calls:

1. **Login = OAuth device code (RFC 8628), no PKCE, no scope.**
   - `POST https://auth.meta.com/oidc/device/authorization/`, form
     `client_id=1031625952748946` → `{device_code, user_code "XXXX-XXXX",
     verification_uri, verification_uri_complete, expires_in: 600, interval: 1}`.
   - Poll `POST https://auth.meta.com/oidc/device/token/`, form
     `grant_type=urn:ietf:params:oauth:grant-type:device_code, device_code, client_id`
     → `400 {"error":"authorization_pending"}` until approved, then
     `200 {"access_token", "token_type":"Bearer"}`. **No refresh token, no
     expires_in.** The token is opaque (not a JWT).
2. **Mint:** `POST https://api.meta.ai/muse-code/key`, Bearer `<access_token>`,
   `x-api-version: 1.0.0`, `{"onboard":false}` → `{api_key (48 chars), base_url,
   is_subs_active, subs_tier_name, require_payment, action_url, …, subs_usage:
   {window:{used_percent, window_duration_mins: 300, resets_at}, weekly:
   {used_percent, resets_at}}}`. Minting again with the same token returns the SAME
   key. The api key cannot mint (401).
3. **Chat:** `POST https://api.meta.ai/v1/responses`, Bearer `<api_key>` — the same
   API the `meta` provider uses, and it works with NO Muse identity header. The
   access token itself is refused there (401). The subscription's models are the
   `*-contributor` ids (`muse-wonder-1.0-contributor`, `muse-spark-1.3-contributor`,
   `muse-spark-1.2-contributor`).
4. **Catalog:** `GET https://api.meta.ai/muse-code/models` (Bearer api key) → the
   OpenAI list with `metadata["muse-code"]`: `is_hidden`, `tool_call`,
   `modalities`, `limit {context: 1007997, output: 128000}`, `variants` (the effort
   levels each model takes; spark-1.2 has no `max`).
5. Muse also posts telemetry to `/muse-code/telemetry/*`: not replicated.

## 2. Design

- **Provider `meta-oauth`** (`internal/providers/meta_oauth.go`), display "Meta
  OAuth", credential type oauth, `Dialect() = openai-responses`. It shares the chat
  with `meta` (the shared Responses dialect and Meta's effort mapping, moved where
  both reach it), and differs only in how it gets the credential.
- **Models: only the `-contributor` ids** (owner's decision: the point is the
  subscription, never per-token billing), from `/muse-code/models`, keeping chat
  models only (not hidden, `tool_call`, text output). Context, output and effort
  levels come from that metadata (source `provider`); all `IsSubscription`, price 0.
- **Credential:** the access token is stored (credentials store, type oauth). The
  api key is minted when needed and kept in memory only; a 401 from the chat
  re-mints once before failing. No refresh exists: a mint refused with 401 means
  "run `harness connect meta-oauth` again".
- **Quota:** `/info` shows it (`QuotaReporter`) from the mint's `subs_usage`:
  "session" (5 h) and "weekly", plan = `subs_tier_name`, through the existing quota
  cache.
- **Identity:** Muse's client id and `User-Agent: muse-build/…` +
  `x-api-version: 1.0.0` on login and mint only. The chat sends nothing of Muse.
- **Proxy:** `Upstream()` with the minted key, the Responses allowlist; another
  instance can share the subscription with a custom `openai-responses` provider.

## 3. The device-code flow in `oauthflow` (option A)

`Start`/`Exchange` keep their stateless two-phase contract:

- `Start` requests the device code and returns `auth_url =
  verification_uri_complete`, `verifier_code = device_code`, plus two ADDITIVE fields:
  `user_code` and `flow: "device_code"` (`"paste_code"` for the existing PKCE flows).
- `Exchange(code, verifier)` ignores `code`, polls the token endpoint with the
  device code every `interval` until approved, denied or expired, and returns the
  credentials. It blocks while the user approves (≤ 10 min).
- The CLI and the TUI read `flow`: for `device_code` they show the code and the
  URL, open the browser and call Exchange without asking for anything; for
  `paste_code` (or a missing field, an older server) they behave as today. No
  frontend knows a provider by name.
- API: `POST /api/oauth/{provider}` start answer gains `user_code` and `flow`; RPC
  `admin/providers/oauth_start` the same; `client.StartOAuth` keeps its signature
  and a new `client.StartOAuthFlow` returns the whole answer.

## 4. Testing

Tests first: the device flow against a fake auth server (pending → approved,
denied, expired, the interval honoured, the client id and grant type sent); the
mint, the model filter on the REAL catalog captured, quota parsing, re-mint on 401;
the CLI and TUI paths for both flows. Mutants. Live: `harness connect meta-oauth`
with the owner's approval, the model list, `/info` quota, a tool task on a
`-contributor` model (no per-token cost).

## 5. Addendum (v0.147.2): encrypted reasoning is not replayed

Found in use: switching model mid-session (`meta-oauth` → `meta`) failed with
`400 reasoning encrypted_content was not issued to this caller`; `meta` →
`codex-oauth` with `invalid_encrypted_content … could not be verified`. An
encrypted-reasoning payload is bound to the account and backend that issued it,
and the session's history carried it to another one. (Same provider and key,
`ember-1.1` → `ember-1.0`, worked.) It surfaced in v0.145.0, which started storing
the payload even with no summary; before, Codex almost never replayed it in
practice and worked fine.

**Owner's decision: option A — never replay it.** No `include:
reasoning.encrypted_content`, the parser stores no payload (a readable summary is
still kept as thinking text), `buildResponsesInput` sends no reasoning item (an
older session's stored payload is ignored), and the Anthropic translators skip a
thinking part that carries an `OpenAIItemID` (a Responses backend's, whose
signature Anthropic would refuse). Without it a request works (measured on Meta);
the model re-reasons from the visible conversation each turn. Meta says that can
"lose the thread in multi-step loops" — not measured.

**If that is noticed, revisit:**
- **B** — store the issuer (provider name) with each thinking part, in the
  session's message log, and replay a payload only to that same provider; drop the
  others when building the request (untagged old history = unknown issuer → not
  replayed to another provider).
- **C** — B, plus a retry without reasoning items on a 400 "not issued to this
  caller" / "could not be verified" (covers the same provider with another
  account).
