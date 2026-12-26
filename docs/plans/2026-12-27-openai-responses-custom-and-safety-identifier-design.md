# Custom `openai-responses` providers + a general `safety_identifier`

Status: approved by the owner (2026-12-27). Target v0.146.0.

## 1. codex-oauth's proxy serves `GET /models` in the standard shape

Measured: `GET /api/providers/codex-oauth/proxy/models` answers **400** without
`?client_version=…` (Codex's backend requires it), and with it, Codex's own catalog
`{"models":[{"slug","visibility","context_window","supported_reasoning_levels",…}]}`,
hidden models (`visibility: "hide"`) included. No OpenAI client can read that.

The proxy now adds `client_version` and translates the answer to
`{"object":"list","data":[{"id","object":"model","created":0,"owned_by":"openai"}]}`
with the `list`-visible models only (`RewriteResponse`, on that route only; the
same mechanism claude-oauth uses). `GET /models/:id` is allowed and answers the
one model (404 for an unknown or hidden one). Anything that called that route
through the proxy got a 400 before, so nothing that worked changes.

## 2. Custom providers of type `openai-responses`

`internal/providers/custom_responses.go` (`CustomResponses`), the structural twin
of `CustomOpenAI` / `CustomAnthropic`: authentication only through the configured
headers, always active, no `connect`.

- Models: `GET <url>/models` in the standard shape (the same reader custom
  `openai` uses), enriched by the catalog; `--models-url` and
  `ProviderWithFetchModels` override it.
- Chat: `llm.DoResponsesStream` to `<url>/responses`.
- Reasoning: the level is sent as it is (`low`…`max`) and `off` sends no
  reasoning object (the backend's default). A level the backend rejects is its
  400, shown as is.
- `Dialect() = openai-responses`, `Upstream()` with the Responses allowlist, so
  instances chain C → B → A.
- Config: `harness provider add x --type openai-responses --url …`, validation
  (`reasoning_split` stays `openai`-only), the OpenAPI enum,
  `admin.RegisterResponses` (+ `harness.NewResponsesProvider`). The
  `TODO(openai-responses)` markers go.
- The motivating case, verified live: B declares
  `--type openai-responses --url http://A/api/providers/codex-oauth/proxy` and uses
  A's ChatGPT subscription — model list and a tool task.

## 3. `safety_identifier`, general to harness

What it is: an opaque, stable id of the END USER that a provider may require
(Meta can make it mandatory per team: 400 without it) so it can act on one abusive
user without blocking the whole account. Harness never generates one: unset means
nothing is sent, as today.

- Carried per request: `types.Request.SafetyIdentifier`, filled by the agent on
  every request, never persisted in a session.
- Three layers, the explicit one wins: SDK (`AgentOptions.SafetyIdentifier`,
  `harness.AgentWithSafetyIdentifier`) > `HARNESS_SAFETY_IDENTIFIER` > the stored
  setting `safety_identifier` (`harness settings set safety_identifier …`,
  `admin.Settings.SetSafetyIdentifier`, `PATCH /api/settings`, RPC admin
  settings; an empty value clears it). The general one wins over any
  particular one: there is NO provider-specific variable (owner's decision — no
  `META_SAFETY_IDENTIFIER`).
- Validated when set: at most 64 characters (Meta's limit), printable, no spaces.
  An invalid value is an error when configuring it (HTTP 422), never a 400 in the
  middle of a session.
- Sent (body field `safety_identifier`) by the providers whose API has it: `meta`,
  custom `openai-responses`, and `openai` (Chat Completions has the same field).
  Every other provider ignores it, so no endpoint that does not know the field
  gets a 400 for it.

## 4. Testing

Tests first, watched failing: the models translation on the REAL catalog measured
(hidden models filtered); the custom provider (body, levels, headers, the chain
through a proxy); the safety layers' precedence, validation, and that the field
reaches the body of exactly the three providers. Mutants. Live: B → A over Codex
(no spend); Meta with the field only if a key is given, else the fake server and
it is said so.
