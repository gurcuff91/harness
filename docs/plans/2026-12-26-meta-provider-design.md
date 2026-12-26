# Meta Model API provider + a shared OpenAI Responses dialect

Status: approved by the owner (2026-12-26), sections 1–3 below. Target v0.145.0.

## 0. What Meta Model API is (measured, not only read)

Docs: https://dev.meta.ai/docs (133 pages; read in full by three sub-agents). Then
MEASURED live with the owner's pay-as-you-go key (~20 small calls, mostly
`muse-ember-1.1`; < $0.01). Where the docs and the API disagreed, the API wins.

- **Auth:** `Authorization: Bearer LLM_<id>_<secret>`. API key only: the Muse Code
  subscription credential is "for use with Muse Code only" and its browser sign-in is
  undocumented, so there is no `meta-oauth`.
- **Protocols:** Responses (`/v1/responses`, recommended), Chat Completions, Messages
  (an adapter over Responses). **Only Responses carries reasoning across turns**
  (`include: ["reasoning.encrypted_content"]`); on Chat Completions external callers
  get reasoning redacted and Meta warns the model "can lose the thread" in tool loops.
- **`/v1/models`** needs a key (401 without / with a bad one — so it validates a key
  for free) and returns ids only (`created: 0`, `owned_by: "meta"`, no metadata for any
  `?client=` tried). 12 ids; 6 chat models: `muse-wonder-1.0`, `muse-spark-1.3/1.2/1.1`,
  `muse-ember-1.1/1.0`. The rest are image, video, voice and SAM.
- **Codex's exact request shape works unchanged** (store:false, encrypted reasoning
  replayed with its id and `summary: []`, assistant `output_text` WITHOUT `phase`,
  `function_call`, `function_call_output` with an image content array): 200. The
  docs' "`phase: commentary` required" and "reasoning must be followed by an
  assistant item" were NOT enforced.
- **Measured 400s:** `reasoning.effort: none` ("Supported values: [minimal, low,
  medium, high, xhigh, max]"), `max` on spark-1.2, `tool_choice` other than `auto`,
  `max_output_tokens < 16`. Unknown model → 404 `model_not_found`.
- **Stream:** `response.created`, `in_progress`, `output_item.added/done`,
  `content_part.*`, `output_text.delta/done` (chunks of ~50 chars),
  `function_call_arguments.*`, `reasoning_summary_*` (spark with `summary: auto`; ember
  sent none even with `detailed`), then `response.completed` **or
  `response.incomplete`** (`incomplete_details.reason: max_output_tokens`, e.g. the
  whole budget spent on reasoning), then `data: [DONE]`. The model stamps
  `phase: "commentary"` on preamble messages.
- **Usage:** `input_tokens` INCLUDES `input_tokens_details.cached_tokens` (6024 in /
  6004 cached on a repeated prompt); `reasoning_tokens` ⊂ `output_tokens`. Caching is
  automatic, writes are free. Headers `x-ratelimit-*` (3000 RPM, 4M TPM); no quota
  endpoint.

## 1. Architecture: a third dialect next to the other two

Today each dialect has its shared implementation in `internal/providers/llm/`
(`openai.go` Chat Completions, `anthropic.go` Messages) and providers only add their
differences. Responses is the exception: it lives entirely inside `codex_oauth.go`.

New **`internal/providers/llm/openai_responses.go`** — the protocol, with no
provider's name in it, the same shape as the other two:

- `ResponsesRequest{ *types.Request, …options }` and
  `DoResponsesStream(ctx, client, url, headers, req, cb)`.
- The body: `store:false`, `include:["reasoning.encrypted_content"]`, `instructions`,
  flat function tools, `tool_choice:"auto"`, `parallel_tool_calls`,
  `prompt_cache_key`.
- The input translation: messages, `function_call`, `function_call_output` (images
  as a content array), encrypted reasoning replayed only with its id and
  `summary: []`.
- The stream parser: today's hardening (closing without a terminal event is an
  error) plus `response.incomplete` and the `error` event.
- Usage: fresh input = input − cached (never negative). Applied to Codex ONLY if its
  own captured streams prove its `input_tokens` also includes the cached ones;
  otherwise Codex keeps today's accounting and it is noted.

Options each provider passes: how it maps thinking levels (a func of level and
model), `ReasoningSummary`, `ProviderName` for errors. Codex keeps everything that is
Codex (OAuth, token refresh, identity headers `originator`/User-Agent/`session-id`/
`ChatGPT-Account-ID`, its catalog, its quota, its 401 "re-authenticate" message) and
calls `DoResponsesStream`. **`meta.go` never imports anything of Codex.**

Unchanged: both report `Dialect() == DialectOpenAIResponses`, so the transparent
proxy serves Meta too. Not included: the `openai-responses` custom-provider type (the
TODO in `registry.go`), much easier after this but a separate piece.

## 2. The `meta` provider (`internal/providers/meta.go`)

- Name `meta`, display "Meta Model API", credential type API key:
  `harness connect meta`, or **`META_MODEL_API_KEY`** (owner's decision: the
  provider-prefixed convention of every other provider, not Meta's own
  `MODEL_API_KEY`).
- Key validation: `GET /v1/models` (free): 200 connects, 401/403 fails without
  storing the key.
- Registered after `synthetic` in `status.go`, reserved in `settings.go`, built in
  `initRegistry`. `Upstream()`: Bearer only; allowed `POST /responses`,
  `POST /chat/completions`, `GET /models`, `GET /models/:id`.
- **No default model** (owner's decision, like every other provider): `meta/<model>`.
- **Models:** the ids `/v1/models` returns, kept by prefix (`muse-wonder-`,
  `muse-spark-`, `muse-ember-`), so a new version appears by itself and image, video,
  voice and SAM never do. What the endpoint does not give comes from a table in code:

| Model | Context | Output | $/1M cached / in / out | `max` |
|---|---|---|---|---|
| muse-wonder-* | 1,048,576 | 131,072 ¹ | 0.20 / 4.00 / 20.00 | yes |
| muse-spark-1.3 | 1,048,576 | 131,072 ¹ | 0.15 / 1.25 / 4.25 | yes |
| muse-spark-1.2 / 1.1 | 1,048,576 | 131,072 ¹ | 0.15 / 1.25 / 4.25 | no |
| muse-ember-1.1 | 1,048,576 | 524,288 | 0.002 / 0.07 / 0.35 | yes |
| muse-ember-1.0 | 1,048,576 | 524,288 | 0.004 / 0.10 / 0.50 ² | yes |

  ¹ Undocumented; Meta's own agent guides use it. ² Above 200K input the whole
  request is billed 0.012 / 0.30 / 1.50: one price per model in `ModelMeta`, so this
  tier is a comment, not modelled. Vision and reasoning on all. An unknown id with a
  known prefix takes its family's row, marked `inferred`.
- **Thinking levels** (always sent explicitly: omitted, Wonder and Ember run at
  `max`): `off` → `minimal` (these models cannot stop reasoning); `low`/`medium`/
  `high`/`xhigh` as themselves; `max` → `max` where the model takes it, else `xhigh`.
  `reasoning.summary: "auto"`. Documented: `off` does not switch reasoning off on Meta.
- **Errors:** `types.NewProviderAPIError("meta", …)` (OpenAI's error shape). Retries
  unchanged (502/503/504; a 429 is a normal error). `response.incomplete` ends the
  turn with what came; reasoning only → the agent's existing `ErrReasoningOnly`.
- Out of scope: quota in `/info` (no endpoint), `x-ratelimit-*`,
  `safety_identifier`, PDF and video.

## 3. Testing and verification

- **Before the refactor:** golden tests pinning Codex's current request BYTES and
  emitted EVENTS on real-shaped histories and captured streams; after the move they
  must be identical. The 17 tests touching these functions move to the dialect;
  Codex-only ones (headers, OAuth, 401) stay.
- **Dialect:** Meta's REAL captured streams as fixtures (key never in them):
  reasoning → commentary → tool call; text with a reasoning summary;
  `response.incomplete` with reasoning only. `error`, `response.failed`, a stream cut
  without a terminal event. Usage split (6024/6004 → 20 fresh + 6004 cached).
- **Provider** (fake server): key validation, the prefix filter on the 12 real ids
  (→ 6), the table, an unknown `muse-spark-1.4` inferred, every level mapping
  (`max` → `xhigh` on spark-1.2), `Upstream()` and the proxy, no Codex header and no
  `phase` in the body, `reasoning.effort` always present.
- **Mutants** on the level mapping, the filter, the usage split, incomplete/error.
- **Live, minimal spend:** `harness connect meta` + `harness providers` (6 models);
  `-p` on `meta/muse-ember-1.1` with a 2–3 tool task judged by the file it changes;
  once on `meta/muse-spark-1.3 --thinking low` for the summary; a short `-p` on
  `codex-oauth` (regression of the shared code). No Wonder, PDF, video, nor
  model-vs-model matrices. The spend is reported from the usage of each response.
- Docs: CHANGELOG 0.145.0, AGENTS.md, the providers page, `make docs`.
