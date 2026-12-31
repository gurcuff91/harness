package server

import (
	"strings"

	"github.com/gurcuff91/harness/internal/version"
)

// docsHTML is the Scalar API reference UI — a single self-contained HTML page
// that loads the OpenAPI spec from /api/docs/openapi.json (same origin, no CORS)
// and renders it using the Scalar CDN bundle. No build step, no extra assets.
const docsHTML = `<!doctype html>
<html lang="en">
  <head>
    <title>Harness API Reference</title>
    <meta charset="utf-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1" />
  </head>
  <body>
    <script id="api-reference" data-url="/api/docs/openapi.json"></script>
    <script src="https://cdn.jsdelivr.net/npm/@scalar/api-reference"></script>
  </body>
</html>`

// openAPISpecJSON returns the OpenAPI 3.0 specification for the Harness HTTP API,
// with version and server address injected at runtime.
func openAPISpecJSON(addr string) string {
	s := strings.ReplaceAll(openAPISpecTemplate, "{{VERSION}}", version.Version)
	s = strings.ReplaceAll(s, "{{ADDR}}", addr)
	return s
}

// openAPISpecTemplate is the hand-written OpenAPI 3.0 spec with {{VERSION}} as
// a placeholder replaced at runtime by openAPISpecJSON().
const openAPISpecTemplate = `{
  "openapi": "3.0.3",
  "info": {
    "title": "Harness API",
    "description": "HTTP/SSE API for the Harness AI agent — sessions, providers, models, schedules, memory, and MCP. A server started with a secret (harness serve --secret, server.WithSecret) requires it on every request but GET /api/server and these docs: send it in the X-Harness-Sec header or as Authorization: Bearer; the answer otherwise is 401. Without TLS the secret travels in the clear.",
    "version": "{{VERSION}}"
  },
  "servers": [
    { "url": "http://{{ADDR}}", "description": "Local in-process server" }
  ],
  "security": [ { "HarnessSecret": [] }, { "BearerSecret": [] } ],
  "tags": [
    { "name": "server",    "description": "Server metadata" },
    { "name": "settings",  "description": "Configuration management" },
    { "name": "providers", "description": "LLM provider connect/disconnect" },
    { "name": "models",    "description": "Available models" },
    { "name": "mcp",       "description": "MCP server status" },
    { "name": "memory",    "description": "Persistent memory: list, search, read, create/update and delete (project-scoped or global)" },
    { "name": "schedules", "description": "Cron-scheduled prompts" },
    { "name": "sessions",  "description": "Agent session lifecycle" }
  ],
  "paths": {
    "/api/server": {
      "get": {
        "tags": ["server"],
        "summary": "Server info",
        "description": "Returns harness version, frontend, URL, and process metadata.",
        "operationId": "getServerInfo",
        "security": [],
        "responses": {
          "200": { "description": "Server info", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ServerInfo" } } } }
        }
      }
    },
    "/api/settings": {
      "get": {
        "tags": ["settings"],
        "summary": "Get settings",
        "operationId": "getSettings",
        "responses": {
          "200": { "description": "Current settings", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Settings" } } } }
        }
      },
      "patch": {
        "tags": ["settings"],
        "summary": "Update settings",
        "operationId": "patchSettings",
        "requestBody": { "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Settings" } } } },
        "responses": {
          "200": { "description": "Updated settings", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Settings" } } } }
        }
      }
    },
    "/api/settings/mcp": {
      "get": {
        "tags": ["settings"],
        "summary": "List MCP server configs",
        "operationId": "listMCPServers",
        "responses": {
          "200": { "description": "MCP server config map", "content": { "application/json": { "schema": { "type": "object" } } } }
        }
      }
    },
    "/api/settings/mcp/{name}": {
      "put": {
        "tags": ["settings"],
        "summary": "Upsert MCP server config",
        "operationId": "putMCPServer",
        "parameters": [{ "name": "name", "in": "path", "required": true, "schema": { "type": "string" } }],
        "requestBody": { "content": { "application/json": { "schema": { "type": "object" } } } },
        "responses": { "200": { "description": "Saved config" } }
      },
      "delete": {
        "tags": ["settings"],
        "summary": "Delete MCP server config",
        "operationId": "deleteMCPServer",
        "parameters": [{ "name": "name", "in": "path", "required": true, "schema": { "type": "string" } }],
        "responses": { "200": { "description": "Deleted", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } } }
      }
    },
    "/api/mcp/status": {
      "get": {
        "tags": ["mcp"],
        "summary": "MCP connection status",
        "description": "Returns live connection status and tool count for each configured MCP server.",
        "operationId": "getMCPStatus",
        "responses": {
          "200": { "description": "MCP status list", "content": { "application/json": { "schema": { "type": "array", "items": { "$ref": "#/components/schemas/MCPStatus" } } } } }
        }
      }
    },
    "/api/settings/provider": {
      "get": {
        "tags": ["settings"],
        "summary": "List custom provider configs",
        "description": "Custom OpenAI-compatible providers (proxies, gateways, self-hosted endpoints) configured under settings.json's \"provider\" collection. Changes take effect after POST /api/settings/provider/reload (or on the next process start).",
        "operationId": "listCustomProviders",
        "responses": {
          "200": { "description": "Custom provider config map", "content": { "application/json": { "schema": { "type": "object" } } } }
        }
      }
    },
    "/api/settings/provider/reload": {
      "post": {
        "tags": ["settings"],
        "summary": "Apply custom providers live",
        "description": "Re-reads settings.json's \"provider\" collection and applies it to the running process: added/edited/disabled/deleted entries take effect without a restart (sessions pick them up at their next turn). Built-in and programmatic providers are untouched; an entry whose name is used by a programmatic provider is skipped (code \"reloaded_with_conflicts\", message lists them).",
        "operationId": "reloadCustomProviders",
        "responses": { "200": { "description": "Applied", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } } }
      }
    },
    "/api/settings/provider/{name}": {
      "put": {
        "tags": ["settings"],
        "summary": "Upsert custom provider config",
        "operationId": "putCustomProvider",
        "parameters": [{ "name": "name", "in": "path", "required": true, "schema": { "type": "string" }, "description": "Provider name — must not collide with a built-in provider" }],
        "requestBody": { "content": { "application/json": { "schema": { "$ref": "#/components/schemas/CustomProvider" } } } },
        "responses": {
          "200": { "description": "Saved config", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/CustomProvider" } } } },
          "422": { "description": "Invalid config (unsupported type, missing url, or reserved name)", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } }
        }
      },
      "delete": {
        "tags": ["settings"],
        "summary": "Delete custom provider config",
        "operationId": "deleteCustomProvider",
        "parameters": [{ "name": "name", "in": "path", "required": true, "schema": { "type": "string" } }],
        "responses": { "200": { "description": "Deleted", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } } }
      }
    },
    "/api/memories": {
      "get": {
        "tags": ["memory"],
        "summary": "List or search memories",
        "description": "Paginated listing (most recently updated first) or full-text search (ranked by relevance). Returns an empty result when the agent has no memory.",
        "operationId": "listMemories",
        "parameters": [
          { "name": "cwd", "in": "query", "schema": { "type": "string" }, "description": "Scope filter: omit for all projects; \"<global>\" for global memories only; a project path for that project's memories plus the global ones" },
          { "name": "query", "in": "query", "schema": { "type": "string" }, "description": "Full-text search (prefix-matched terms, ANDed); omit to list" },
          { "name": "include_content", "in": "query", "schema": { "type": "boolean", "default": true }, "description": "false = lightweight listing without content" },
          { "name": "skip", "in": "query", "schema": { "type": "integer", "default": 0 } },
          { "name": "limit", "in": "query", "schema": { "type": "integer", "default": 10 } }
        ],
        "responses": {
          "200": { "description": "Memory search result", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/MemorySearchResult" } } } }
        }
      }
    },
    "/api/memories/{slug}": {
      "get": {
        "tags": ["memory"],
        "summary": "Get one memory",
        "operationId": "getMemory",
        "parameters": [
          { "name": "slug", "in": "path", "required": true, "schema": { "type": "string" }, "description": "Memory id within its scope (kebab-case by convention; URL-escape anything else)" },
          { "name": "cwd", "in": "query", "required": true, "schema": { "type": "string" }, "description": "Scope: the project path, or \"<global>\" for a global (cross-project) memory" }
        ],
        "responses": {
          "200": { "description": "The memory", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/MemoryEntry" } } } },
          "400": { "description": "Missing cwd or slug", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } },
          "404": { "description": "Memory not found", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } },
          "503": { "description": "Memory is not enabled on this agent", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } }
        }
      },
      "put": {
        "tags": ["memory"],
        "summary": "Create or update a memory",
        "description": "Upsert by scope + slug (same semantics as the agent's MemoWrite tool). Returns the stored memory.",
        "operationId": "putMemory",
        "parameters": [
          { "name": "slug", "in": "path", "required": true, "schema": { "type": "string" }, "description": "Memory id within its scope (kebab-case by convention; URL-escape anything else)" },
          { "name": "cwd", "in": "query", "required": true, "schema": { "type": "string" }, "description": "Scope: the project path, or \"<global>\" for a global (cross-project) memory" }
        ],
        "requestBody": {
          "required": true,
          "content": { "application/json": { "schema": { "type": "object", "required": ["content"], "properties": { "content": { "type": "string", "description": "The memory text (must not be blank)" } } } } }
        },
        "responses": {
          "200": { "description": "Updated", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/MemoryEntry" } } } },
          "201": { "description": "Created", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/MemoryEntry" } } } },
          "400": { "description": "Missing cwd/slug or malformed JSON", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } },
          "422": { "description": "Blank content", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } },
          "503": { "description": "Memory is not enabled on this agent", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } }
        }
      },
      "delete": {
        "tags": ["memory"],
        "summary": "Delete a memory",
        "operationId": "deleteMemory",
        "parameters": [
          { "name": "slug", "in": "path", "required": true, "schema": { "type": "string" }, "description": "Memory id within its scope (kebab-case by convention; URL-escape anything else)" },
          { "name": "cwd", "in": "query", "required": true, "schema": { "type": "string" }, "description": "Scope: the project path, or \"<global>\" for a global (cross-project) memory" }
        ],
        "responses": {
          "200": { "description": "Deleted", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } },
          "400": { "description": "Missing cwd or slug", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } },
          "404": { "description": "Memory not found", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } },
          "503": { "description": "Memory is not enabled on this agent", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } }
        }
      }
    },
    "/api/schedules": {
      "get": {
        "tags": ["schedules"],
        "summary": "List schedules",
        "operationId": "listSchedules",
        "parameters": [
          { "name": "owner", "in": "query", "schema": { "type": "string" }, "description": "Filter by owner session ID" }
        ],
        "responses": {
          "200": { "description": "Schedule list", "content": { "application/json": { "schema": { "type": "array", "items": { "$ref": "#/components/schemas/Schedule" } } } } }
        }
      }
    },
    "/api/providers": {
      "get": {
        "tags": ["providers"],
        "summary": "List providers",
        "operationId": "listProviders",
        "responses": {
          "200": { "description": "Provider list", "content": { "application/json": { "schema": { "type": "array", "items": { "$ref": "#/components/schemas/Provider" } } } } }
        }
      }
    },
    "/api/providers/{name}/connect": {
      "post": {
        "tags": ["providers"],
        "summary": "Connect provider",
        "description": "Connects an LLM provider using an API key or OAuth credentials. Validates by fetching models.",
        "operationId": "connectProvider",
        "parameters": [{ "name": "name", "in": "path", "required": true, "schema": { "type": "string" } }],
        "requestBody": {
          "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ConnectRequest" } } }
        },
        "responses": {
          "200": { "description": "Connected", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } },
          "400": { "description": "Invalid credentials" }
        }
      }
    },
    "/api/providers/{name}/disconnect": {
      "post": {
        "tags": ["providers"],
        "summary": "Disconnect provider",
        "operationId": "disconnectProvider",
        "parameters": [{ "name": "name", "in": "path", "required": true, "schema": { "type": "string" } }],
        "responses": {
          "200": { "description": "Disconnected", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } }
        }
      }
    },
    "/api/providers/{name}/quota": {
      "get": {
        "tags": ["providers"],
        "summary": "Provider subscription usage",
        "description": "The provider's subscription usage in ONE format, whatever its own API looks like: usage windows (used_percent 0-100 — providers that report what remains are converted — and resets_at, UTC) and, for providers that meter dollars, a balance. Supported: claude-oauth, codex-oauth, meta-oauth, minimax, synthetic, opencode-go, ollama-cloud. Cached in memory per provider for 60 s; refresh=true asks the provider again, but never more than once every 5 s. When the provider cannot be read (rate limited, failing) and an earlier reading exists, that reading is returned with stale: true (fetched_at says how old it is) and a Retry-After header when the provider set one. 404 unknown provider, a provider that reports no quota, or an account without one; 409 not connected; 502 the provider could not be read and there is no earlier reading.",
        "operationId": "providerQuota",
        "parameters": [
          { "name": "name", "in": "path", "required": true, "schema": { "type": "string" } },
          { "name": "refresh", "in": "query", "required": false, "schema": { "type": "boolean" }, "description": "Bypass the 60 s cache (at most one provider call every 5 s)." }
        ],
        "responses": {
          "200": { "description": "Usage", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Quota" } } } },
          "404": { "description": "Unknown provider, or no quota for it / this account" },
          "409": { "description": "Provider not connected" },
          "502": { "description": "The provider could not be read and there is no earlier reading" }
        }
      }
    },
    "/api/providers/{name}/proxy/{path}": {
      "post": {
        "tags": ["providers"],
        "summary": "Transparent proxy to a provider's native API",
        "description": "Calls a connected provider's own API (Anthropic Messages, OpenAI Chat Completions, Codex Responses, …) in ITS dialect, without a session: the request body and the response — SSE streams included, flushed as they arrive — pass through untouched, and harness supplies the credentials (OAuth refresh included) and identity headers. Point a vendor SDK's base URL at /api/providers/{name}/proxy (any API key; Authorization/x-api-key headers sent by the caller are dropped). {path} is relative to the provider's native base URL: anthropic and claude-oauth → /v1/messages, /v1/messages/count_tokens (POST), /v1/models (GET); openai-style providers (openai, minimax, opencode-go, ollama-cloud and custom ones) → /chat/completions, /models; codex-oauth, meta, meta-oauth and custom openai-responses providers → /responses, /models; ollama → /v1/chat/completions, /v1/models, /api/chat, /api/generate, /api/tags, /api/show. Anything else is 403. What the caller omits (tools, system prompt, max_tokens) is simply absent: the provider answers with its own error where its API requires it. Nothing is created or persisted. The one adapted provider is claude-oauth, whose backend only accepts Claude Code-shaped requests: harness prepends the Claude Code identity block to system, maps tool names to Claude Code's (Fetch→WebFetch, others→mcp__x__<name>) and back in the response, and adds the billing header. The upstream's own status and body are returned as-is, 4xx/5xx included; harness's own errors use the standard error shape: 404 unknown provider, 409 provider not connected, 403 path/method not allowed, 400 unusable path or (claude-oauth) body, 413 body over the limit (32 MiB by default), 502 upstream unreachable. A stream that goes silent for 3 minutes is aborted, and the upstream call is cancelled when the caller disconnects.",
        "operationId": "providerProxy",
        "parameters": [
          { "name": "name", "in": "path", "required": true, "schema": { "type": "string" } },
          { "name": "path", "in": "path", "required": true, "description": "Path relative to the provider's native base URL (may contain slashes).", "schema": { "type": "string" }, "allowReserved": true }
        ],
        "requestBody": { "required": false, "content": { "application/json": { "schema": { "type": "object", "description": "The provider's own request body, verbatim." } } } },
        "responses": {
          "200": { "description": "The provider's own response (JSON or text/event-stream), verbatim. Any other status the upstream returns is passed through too." },
          "400": { "description": "Invalid path, or (claude-oauth) a body that is not a Messages request" },
          "403": { "description": "Method/path not allowed through this provider's proxy" },
          "404": { "description": "Unknown provider" },
          "409": { "description": "Provider not connected" },
          "413": { "description": "Request body over the proxy limit" },
          "502": { "description": "Provider unreachable" }
        }
      },
      "get": {
        "tags": ["providers"],
        "summary": "Transparent proxy to a provider's native API (GET, e.g. /v1/models)",
        "description": "Same proxy as the POST operation, for the provider's read-only endpoints (model listing).",
        "operationId": "providerProxyGet",
        "parameters": [
          { "name": "name", "in": "path", "required": true, "schema": { "type": "string" } },
          { "name": "path", "in": "path", "required": true, "schema": { "type": "string" }, "allowReserved": true }
        ],
        "responses": { "200": { "description": "The provider's own response, verbatim." } }
      }
    },
    "/api/models": {
      "get": {
        "tags": ["models"],
        "summary": "List models",
        "description": "The model registry: every model of every active provider with its capabilities, pricing and provenance (see the Model schema). An active provider whose model fetch fails, or that does not answer within 5 seconds, simply contributes nothing here — GET /api/providers reports why (its 'error' field, e.g. not responding), and ?provider= waits for it (up to 30 seconds) and turns a failure into an error response. A late answer is there in a later call. When no provider has answered in time, the call waits for the first that does.",
        "operationId": "listModels",
        "parameters": [
          { "name": "provider", "in": "query", "required": false, "description": "Restrict to one provider. With it, a problem is reported instead of hidden: 404 unknown provider, 409 not connected, 502 its model fetch failed (with the provider's own message).", "schema": { "type": "string" } }
        ],
        "responses": {
          "200": { "description": "Model list", "content": { "application/json": { "schema": { "type": "array", "items": { "$ref": "#/components/schemas/Model" } } } } },
          "400": { "description": "Empty provider" },
          "404": { "description": "Unknown provider (with ?provider=)" },
          "409": { "description": "Provider not connected (with ?provider=)" },
          "502": { "description": "The provider's model fetch failed (with ?provider=)" }
        }
      }
    },
    "/api/models/{provider}/{id}": {
      "get": {
        "tags": ["models"],
        "summary": "Get one model",
        "description": "One model's full listing (see the Model schema). {id} is the provider-local model id and may contain slashes or colons (org/model, gemma3:4b).",
        "operationId": "getModel",
        "parameters": [
          { "name": "provider", "in": "path", "required": true, "schema": { "type": "string" } },
          { "name": "id", "in": "path", "required": true, "description": "Provider-local model id (may contain slashes).", "schema": { "type": "string" }, "allowReserved": true }
        ],
        "responses": {
          "200": { "description": "The model", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Model" } } } },
          "404": { "description": "Unknown provider or model" },
          "409": { "description": "Provider not connected" },
          "502": { "description": "The provider's model fetch failed" }
        }
      }
    },
    "/api/sessions": {
      "get": {
        "tags": ["sessions"],
        "summary": "List sessions",
        "description": "Persisted sessions (every session ever saved, active or not).",
        "operationId": "listSessions",
        "parameters": [
          { "name": "cwd", "in": "query", "schema": { "type": "string" }, "description": "Filter by working directory" }
        ],
        "responses": {
          "200": { "description": "Session list", "content": { "application/json": { "schema": { "type": "array", "items": { "$ref": "#/components/schemas/SessionMeta" } } } } }
        }
      },
      "post": {
        "tags": ["sessions"],
        "summary": "Create session",
        "operationId": "createSession",
        "requestBody": {
          "required": true,
          "content": { "application/json": { "schema": { "$ref": "#/components/schemas/CreateSessionRequest" } } }
        },
        "responses": {
          "201": { "description": "Session created", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/SessionDetail" } } } }
        }
      }
    },
    "/api/sessions/{id}": {
      "get": {
        "tags": ["sessions"],
        "summary": "Get session",
        "operationId": "getSession",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "responses": {
          "200": { "description": "Session detail", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/SessionDetail" } } } }
        }
      },
      "delete": {
        "tags": ["sessions"],
        "summary": "Delete session",
        "operationId": "deleteSession",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "responses": {
          "200": { "description": "Deleted", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } }
        }
      }
    },
    "/api/sessions/{id}/close": {
      "post": {
        "tags": ["sessions"],
        "summary": "Close session",
        "description": "Flushes the session to disk and deactivates it.",
        "operationId": "closeSession",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "responses": {
          "200": { "description": "Closed", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } }
        }
      }
    },
    "/api/sessions/{id}/resume": {
      "post": {
        "tags": ["sessions"],
        "summary": "Resume session",
        "description": "Reactivates a persisted session, loading its history from disk. The body is optional. Models are scoped per session, so the session's own model is used when it is available; if its provider is not (disconnected, credentials removed, model retired) the session still opens — on the harness's default model (settings 'active_model', else the first available model of any provider) — and the response carries 'model_fallback' saying what changed. The new model is persisted. Only when neither the session's model nor any fallback is available is the resume refused (409).",
        "operationId": "resumeSession",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "requestBody": {
          "required": false,
          "content": { "application/json": { "schema": { "type": "object", "properties": {
            "profiles": { "type": "array", "items": { "type": "string" }, "description": "Profile names that REPLACE the session's persisted binding: absent or null = unchanged, [] = remove them all, names = exactly those. If the session is already active, a changed binding applies at its next turn boundary, never mid-turn. Unknown name → 400." },
            "directives": { "type": "array", "items": { "type": "string" }, "description": "Instruction text for THIS session's system prompt only, after the agent's and the enabled profiles'. Not stored: pass it again on every open that should carry it. Ignored when the session is already open." },
            "channels": { "type": "array", "items": { "type": "object", "required": ["type", "ref"], "properties": { "type": { "type": "string", "example": "slack" }, "ref": { "type": "string", "example": "producto-y", "description": "Conversation id, or a name/person the channel resolves (Slack: C…/G…/D… id, U… user id for their DM, or a channel name with or without #)." } } }, "description": "External conversations the reopened session listens to while it is open (never persisted; a resume without them listens to none). Taken by another live session → 409; unknown type or unresolvable ref → 400; asking an already-open session for a conversation it does not listen to → 400." }
          } } } }
        },
        "responses": {
          "200": { "description": "Resumed (or already active — idempotent). May carry 'model_fallback'.", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/SessionDetail" } } } },
          "404": { "description": "Session not found" },
          "409": { "description": "The session's model is unavailable AND there is no model to fall back to — connect a provider or set a default model" }
        }
      }
    },
    "/api/sessions/{id}/export": {
      "get": {
        "tags": ["sessions"],
        "summary": "Export a session",
        "description": "Streams the session (open or closed) as a JSONL export: line 1 is a header {format: \"harness-session-export\", version: 1, exported_at, harness, meta}, every following line is one message of its log, exactly as stored. Content-Disposition carries the proposed file name (<name>-<id8>.export.jsonl). 404 when the session does not exist.",
        "operationId": "exportSession",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string" } }],
        "responses": {
          "200": { "description": "The export", "content": { "application/x-ndjson": { "schema": { "type": "string" } } } },
          "404": { "description": "No such session" }
        }
      }
    },
    "/api/sessions/import": {
      "post": {
        "tags": ["sessions"],
        "summary": "Import a session export",
        "description": "The body is a session export (what GET /api/sessions/{id}/export returns). It is opened as a NEW session — a new id, created now, the same conversation, name, model (falling back like a resume when unavailable), thinking, compaction state and stats; nothing existing is touched. 400 when the body is not a valid export (the message names the line; nothing is created), 413 when it exceeds the server's limit (1 GiB by default).",
        "operationId": "importSession",
        "parameters": [
          { "name": "cwd", "in": "query", "required": false, "schema": { "type": "string" }, "description": "Project directory of the new session (default: the exported one's)." },
          { "name": "channel", "in": "query", "required": false, "schema": { "type": "string" }, "description": "type:ref of an input channel to bind (repeatable); none is inherited." }
        ],
        "requestBody": { "required": true, "content": { "application/x-ndjson": { "schema": { "type": "string" } } } },
        "responses": {
          "201": { "description": "The new session", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/SessionDetail" } } } },
          "400": { "description": "Not a valid session export" },
          "413": { "description": "Body over the import limit" }
        }
      }
    },
    "/api/sessions/{id}/fork": {
      "post": {
        "tags": ["sessions"],
        "summary": "Fork session",
        "description": "Creates a new session that is an exact copy of the parent (same history, model, stats) with a new ID and fresh timestamps. Returns 409 if the parent is busy.",
        "operationId": "forkSession",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "requestBody": {
          "required": false,
          "content": { "application/json": { "schema": { "type": "object", "properties": {
            "channels": { "type": "array", "items": { "type": "object", "required": ["type", "ref"], "properties": { "type": { "type": "string" }, "ref": { "type": "string" } } }, "description": "Conversations the fork listens to (it never inherits its parent's)." },
            "profiles": { "type": "array", "items": { "type": "string" }, "description": "Profile names that REPLACE the ones the fork inherits from its parent: absent or null = the parent's, [] = none. Unknown name → 400." },
            "directives": { "type": "array", "items": { "type": "string" }, "description": "Instruction text for THIS session's system prompt only, after the agent's and the enabled profiles'. Not stored: pass it again on every open that should carry it." }
          } } } }
        },
        "responses": {
          "201": { "description": "Fork created", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/SessionDetail" } } } },
          "400": { "description": "Unknown profile or invalid channel" },
          "404": { "description": "Session not found" },
          "409": { "description": "Session is busy" }
        }
      }
    },
    "/api/sessions/{id}/prompt": {
      "post": {
        "tags": ["sessions"],
        "summary": "Send prompt (async)",
        "description": "Queues a user prompt into the session. Returns immediately with status 'started' or 'queued'.",
        "operationId": "sendPrompt",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "requestBody": {
          "required": true,
          "content": { "application/json": { "schema": { "$ref": "#/components/schemas/PromptRequest" } } }
        },
        "responses": {
          "202": { "description": "Prompt accepted", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } }
        }
      }
    },
    "/api/sessions/{id}/ask": {
      "post": {
        "tags": ["sessions"],
        "summary": "Send prompt (sync)",
        "description": "Sends a prompt and blocks until the agent's turn completes, returning the final assistant text. The synchronous counterpart to /prompt (fire-and-forget). The HTTP client controls the timeout via its own request context.",
        "operationId": "ask",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "requestBody": {
          "required": true,
          "content": { "application/json": { "schema": { "$ref": "#/components/schemas/PromptRequest" } } }
        },
        "responses": {
          "200": { "description": "Agent response", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/AskResponse" } } } },
          "400": { "description": "Bad request (missing text, images unsupported)", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } },
          "404": { "description": "Session not found", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } },
          "500": { "description": "Agent error", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } }
        }
      }
    },
    "/api/sessions/{id}/events": {
      "get": {
        "tags": ["sessions"],
        "summary": "Stream events (SSE)",
        "description": "Opens a Server-Sent Events stream for the session. Emits turn_start, loop_start, thinking, text, tool_start, tool_args, tool_call, tool_result, tokens, turn_end, error, and more.",
        "operationId": "streamEvents",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "responses": {
          "200": { "description": "SSE stream", "content": { "text/event-stream": { "schema": { "type": "string" } } } }
        }
      }
    },
    "/api/sessions/{id}/commands": {
      "get": {
        "tags": ["sessions"],
        "summary": "List commands",
        "description": "Returns the dynamic command set the session accepts (built-ins + loaded skills).",
        "operationId": "listCommands",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "responses": {
          "200": { "description": "Command list", "content": { "application/json": { "schema": { "type": "array", "items": { "$ref": "#/components/schemas/CommandDef" } } } } }
        }
      },
      "post": {
        "tags": ["sessions"],
        "summary": "Execute command",
        "description": "Runs a session command. Built-ins: compact, reset, rename, model, thinking. Skills: skill:<name>.",
        "operationId": "execCommand",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "requestBody": {
          "required": true,
          "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ExecCommandRequest" } } }
        },
        "responses": {
          "200": { "description": "Command result", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } },
          "202": { "description": "Command started async (compact, skill)" },
          "400": { "description": "Unknown command or bad params" },
          "409": { "description": "Session is busy" }
        }
      }
    },
    "/api/sessions/{id}/messages": {
      "get": {
        "tags": ["sessions"],
        "summary": "Get message history",
        "description": "Returns the session's message history as a plain JSON array — all of it by default, or a suffix: ?from=<n> starts at absolute index n (n >= total returns []), ?compactions=<k> starts just after the k-th-to-last compaction checkpoint (k >= 1; with fewer checkpoints than k the whole history is returned). from and compactions are mutually exclusive (400 if both). X-Messages-From is the absolute index of the first returned message (the {index} the image endpoint counts from) and X-Messages-Total the length of the full log. The skipped part of the log is never parsed, so the tail of a huge compacted session is cheap. Works for active and persisted sessions.",
        "operationId": "getMessages",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } },
          { "name": "from", "in": "query", "required": false, "description": "Start at this absolute message index (>= 0). Mutually exclusive with compactions.", "schema": { "type": "integer", "minimum": 0 } },
          { "name": "compactions", "in": "query", "required": false, "description": "Start just after the k-th-to-last compaction checkpoint (k >= 1; the TUI uses 2). Mutually exclusive with from.", "schema": { "type": "integer", "minimum": 1 } }
        ],
        "responses": {
          "200": {
            "description": "Message list",
            "headers": {
              "X-Messages-From": { "description": "Absolute index of the first returned message.", "schema": { "type": "integer" } },
              "X-Messages-Total": { "description": "Number of messages in the full log.", "schema": { "type": "integer" } }
            },
            "content": { "application/json": { "schema": { "type": "array", "items": { "$ref": "#/components/schemas/Message" } } } }
          },
          "400": { "description": "Invalid from/compactions (negative, non-numeric, compactions < 1) or both given" },
          "404": { "description": "Session not found" }
        }
      }
    },
    "/api/sessions/{id}/messages/{index}/images/{n}": {
      "get": {
        "tags": ["sessions"],
        "summary": "Get a message image",
        "description": "Raw bytes of the n-th image (0-based, in message order) of the message at absolute history index {index} — what received_prompt/follow_up_start's message_index + images point at, and an alternative to decoding base64 from /messages. Works for active and persisted sessions. Cached as immutable; the ETag changes after a /reset (which reuses indices).",
        "operationId": "getMessageImage",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } },
          { "name": "index", "in": "path", "required": true, "schema": { "type": "integer", "minimum": 0 } },
          { "name": "n", "in": "path", "required": true, "schema": { "type": "integer", "minimum": 0 } }
        ],
        "responses": {
          "200": { "description": "The image (Content-Type is the image's own MIME type; Cache-Control: private, max-age=31536000, immutable; ETag)", "content": { "image/*": { "schema": { "type": "string", "format": "binary" } } } },
          "304": { "description": "Not modified (If-None-Match matched the ETag)" },
          "400": { "description": "index or n is not a non-negative integer", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } },
          "404": { "description": "Session, message or image not found", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } }
        }
      }
    },
    "/api/sessions/{id}/stop": {
      "post": {
        "tags": ["sessions"],
        "summary": "Stop session",
        "description": "Cancels the current in-flight turn.",
        "operationId": "stopSession",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "responses": {
          "200": { "description": "Stopped", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/Status" } } } }
        }
      }
    },
    "/api/sessions/{id}/info": {
      "get": {
        "tags": ["sessions"],
        "summary": "Session info",
        "description": "Returns a single-round-trip snapshot of session metadata, stats, MCP count, schedule count, and busy state.",
        "operationId": "getSessionInfo",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "responses": {
          "200": { "description": "Session info", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/SessionInfo" } } } }
        }
      }
    },
    "/api/sessions/{id}/context": {
      "get": {
        "tags": ["sessions"],
        "summary": "Context breakdown",
        "description": "Returns estimated token counts for system, tools, and conversation slots in the model's context window.",
        "operationId": "getSessionContext",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "responses": {
          "200": { "description": "Context breakdown", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ContextBreakdown" } } } }
        }
      }
    },
    "/api/sessions/{id}/sysprompt": {
      "get": {
        "tags": ["sessions"],
        "summary": "System prompt",
        "description": "Returns the full system prompt the session sends to the provider — base prompt, skills, project context, memory block and every directive (agent-wide plus the session's own) — as raw markdown. Only valid for active sessions; safe while the session is busy.",
        "operationId": "getSessionSystemPrompt",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "responses": {
          "200": { "description": "The system prompt", "content": { "text/markdown": { "schema": { "type": "string" } } } },
          "400": { "description": "Session is not active", "content": { "application/json": { "schema": { "$ref": "#/components/schemas/ErrorResponse" } } } }
        }
      }
    },
    "/api/sessions/{id}/tools": {
      "get": {
        "tags": ["sessions"],
        "summary": "List session tools",
        "description": "Returns the full set of tool definitions (name, description, input_schema) currently registered for the session — the exact set sent to the provider on the next turn, including any MCP tools and SDK-supplied tools alongside the built-ins. Pure introspection, not tied to any transport.",
        "operationId": "getSessionTools",
        "parameters": [{ "name": "id", "in": "path", "required": true, "schema": { "type": "string", "format": "uuid" } }],
        "responses": {
          "200": { "description": "Tool definitions", "content": { "application/json": { "schema": { "type": "array", "items": { "$ref": "#/components/schemas/ToolDef" } } } } }
        }
      }
    }
  },
  "components": {
    "securitySchemes": {
      "HarnessSecret": { "type": "apiKey", "in": "header", "name": "X-Harness-Sec", "description": "The server's secret, when it was started with one." },
      "BearerSecret":  { "type": "http", "scheme": "bearer", "description": "The same secret as an Authorization: Bearer token." }
    },
    "schemas": {
      "Status": {
        "type": "object",
        "properties": {
          "status": {
            "type": "object",
            "properties": {
              "code":    { "type": "string", "example": "ok" },
              "message": { "type": "string" }
            }
          }
        }
      },
      "ServerInfo": {
        "type": "object",
        "properties": {
          "name":       { "type": "string", "example": "harness" },
          "version":    { "type": "string", "example": "v0.73.74" },
          "frontend":  { "type": "string", "example": "tui", "description": "Calling frontend (tui, acp, server, cli)" },
          "url":        { "type": "string", "example": "http://127.0.0.1:52341" },
          "cwd":        { "type": "string", "example": "/Users/gustavo/Workspace/harness" },
          "pid":        { "type": "integer", "example": 92807 },
          "started_at": { "type": "string", "format": "date-time", "example": "2026-07-31T00:22:16Z" }
        }
      },
      "Settings": {
        "type": "object",
        "properties": {
          "active_model":   { "type": "string", "example": "anthropic/claude-opus-4-8" },
          "thinking_level": { "type": "string", "enum": ["off","low","medium","high","xhigh","max"] },
          "safety_identifier": { "type": "string", "maxLength": 64, "example": "a1b2c3d4", "description": "The stored end-user id sent (as safety_identifier) to providers whose API has the field: meta, openai, and custom openai-responses providers; some providers (Meta) can require it per account. At most 64 printable ASCII characters, no spaces (else 422); PATCH with \"\" clears it. Omitted when none is stored. HARNESS_SAFETY_IDENTIFIER, and an agent's own value (SDK), win over it at request time. Harness never generates one." }
        }
      },
      "Provider": {
        "type": "object",
        "properties": {
          "name":            { "type": "string", "example": "claude-oauth" },
          "display_name":    { "type": "string" },
          "description":     { "type": "string" },
          "active":          { "type": "boolean" },
          "activation":      { "type": "string", "enum": ["credentials","env","auto","inactive"] },
          "is_subscription": { "type": "boolean" },
          "credential_type": { "type": "string", "enum": ["api_key","oauth","none"] },
          "model_count":     { "type": "integer" },
          "error":           { "type": "string", "description": "Why an ACTIVE provider has no models right now (its model fetch failed: expired token, unreachable, rejected key…) — what model_count 0 alone hides. Omitted when there is nothing to report." },
          "dialect":         { "type": "string", "enum": ["anthropic","openai","openai-responses","ollama"], "description": "Wire dialect of the provider's native API — what its proxy speaks." },
          "proxy_path":      { "type": "string", "example": "/api/providers/claude-oauth/proxy", "description": "The provider's transparent-proxy root on this server." }
        }
      },
      "Quota": {
        "type": "object",
        "required": ["provider", "fetched_at", "windows"],
        "properties": {
          "provider":   { "type": "string", "example": "claude-oauth" },
          "plan":       { "type": "string", "description": "Plan name the provider reports (free, plus, pro…); omitted when it says none." },
          "fetched_at": { "type": "string", "format": "date-time", "description": "When this reading was taken from the provider." },
          "stale":      { "type": "boolean", "description": "true when the provider could not be read just now and this is the last good reading." },
          "windows": {
            "type": "array",
            "items": {
              "type": "object",
              "required": ["name", "label", "used_percent"],
              "properties": {
                "name":         { "type": "string", "example": "weekly", "description": "Stable key, unique within the quota (session, weekly, weekly:<model>, general:interval…)." },
                "label":        { "type": "string", "example": "Weekly (all models)" },
                "scope":        { "type": "string", "description": "What the window is restricted to (a model family, a bucket such as video or search); omitted when it covers everything." },
                "used_percent": { "type": "number", "minimum": 0, "maximum": 100 },
                "resets_at":    { "type": "string", "format": "date-time", "description": "UTC; omitted when unknown." },
                "stale":        { "type": "boolean", "description": "true when this window comes from an earlier reading because the provider did not send it this time (meta-oauth's weekly window between 5-hour windows); omitted otherwise." }
              }
            }
          },
          "note": { "type": "string", "description": "Explains a reading that lacks what the provider usually sends: meta-oauth between 5-hour windows, when Meta sends no usage at all until the subscription is used again. Omitted when there is nothing to explain." },
          "balance": {
            "type": "object",
            "description": "A dollar allowance (ollama-cloud). Omitted for providers that meter percentages only.",
            "properties": {
              "remaining_usd": { "type": "number", "description": "Included plus purchased balance left." },
              "allowance_usd": { "type": "number", "description": "The plan's included allowance for the period." },
              "resets_at":     { "type": "string", "format": "date-time" }
            }
          }
        }
      },
      "ConnectRequest": {
        "type": "object",
        "properties": {
          "api_key":       { "type": "string" },
          "access_token":  { "type": "string" },
          "refresh_token": { "type": "string" },
          "expires_at":    { "type": "integer", "format": "int64", "description": "Unix milliseconds" }
        }
      },
      "Model": {
        "type": "object",
        "description": "One model of one provider with everything harness knows about it, assembled from the provider's own API first, then the OpenRouter catalog, a small built-in table and name inference — 'sources' says which.",
        "properties": {
          "model":             { "type": "string", "example": "anthropic/claude-opus-4-8", "description": "provider/model — what NewSession and /api/sessions take." },
          "provider":          { "type": "string", "example": "anthropic" },
          "dialect":           { "type": "string", "enum": ["anthropic","openai","openai-responses","ollama"], "description": "Wire dialect of the provider's native API — what its proxy (/api/providers/{provider}/proxy) speaks." },
          "id":                { "type": "string", "description": "Provider-local model id (what the provider's own API and the proxy take)." },
          "display_name":      { "type": "string", "description": "Human-friendly name; falls back to id (sources.display_name = default)." },
          "context_window":    { "type": "integer", "description": "Tokens." },
          "max_tokens":        { "type": "integer", "description": "Output-token ceiling of the model's catalog entry." },
          "vision":            { "type": "boolean", "description": "Accepts image input." },
          "thinking":          { "type": "boolean", "description": "Supports reasoning/thinking." },
          "thinking_adaptive": { "type": "boolean", "description": "Anthropic adaptive thinking (effort-driven)." },
          "thinking_legacy":   { "type": "boolean", "description": "Anthropic legacy budget_tokens thinking." },
          "effort_levels":     { "type": "object", "additionalProperties": { "type": "boolean" }, "description": "Which of low|medium|high|xhigh|max this model supports. Absent or missing key = not reported, NOT unsupported." },
          "input_price":       { "type": "number", "description": "USD per million input tokens. Read with sources.pricing: 0 is free only when the source is catalog/provider, unknown otherwise." },
          "output_price":      { "type": "number", "description": "USD per million output tokens." },
          "cache_read":        { "type": "number", "description": "USD per million cache-read tokens." },
          "cache_write":       { "type": "number", "description": "USD per million cache-write tokens." },
          "is_subscription":   { "type": "boolean", "description": "Billed as a flat fee (Claude Max, Codex, OpenCode Go, MiniMax subscription keys) — prices then are informational." },
          "sources":           { "type": "object", "additionalProperties": { "type": "string", "enum": ["provider","catalog","registry","inferred","default","unknown"] }, "description": "Where each datum came from, by group: display_name, context_window, max_tokens, vision, thinking, pricing. provider = the provider's own API (authoritative); catalog = OpenRouter (a fallback, may describe a different deployment); registry = harness's built-in table; inferred = guessed from the name; default = nothing knew, a generic default (128k context, 32k output, capability false, name = id); unknown = pricing only, no source had prices so the 0s mean no data. Omitted for models built without provenance (a custom provider's own fetch hook)." }
        }
      },
      "MCPStatus": {
        "type": "object",
        "properties": {
          "name":       { "type": "string" },
          "connected":  { "type": "boolean" },
          "tool_count": { "type": "integer" },
          "error":      { "type": "string" }
        }
      },
      "CustomProvider": {
        "type": "object",
        "required": ["type", "url"],
        "properties": {
          "type":       { "type": "string", "enum": ["openai","anthropic","openai-responses"], "description": "API dialect: openai (Chat Completions), anthropic (Messages — Anthropic itself, a gateway, or another harness instance's provider proxy, e.g. url http://host:8080/api/providers/claude-oauth/proxy to share that instance's subscription) or openai-responses (the OpenAI Responses API — e.g. url http://host:8080/api/providers/codex-oauth/proxy to share that instance's ChatGPT subscription; a thinking level is sent as it is, off sends none)" },
          "url":        { "type": "string", "example": "https://my-proxy.internal/v1", "description": "openai and openai-responses: the base URL including any /v1 (/chat/completions or /responses, and /models, are appended). anthropic: the API root WITHOUT /v1 — /v1/messages and /v1/models are appended" },
          "models_url": { "type": "string", "description": "Models listing URL; defaults to \"<url>/models\" (openai, openai-responses) or \"<url>/v1/models\" (anthropic) when omitted" },
          "headers":    { "type": "object", "additionalProperties": { "type": "string" }, "description": "Extra HTTP headers sent on every request" },
          "display":    { "type": "string", "description": "Human-friendly display name; defaults to the provider name (the map key) when omitted" },
          "disabled":   { "type": "boolean", "description": "Enabled by default; set true to skip loading this provider" },
          "reasoning_split": { "type": "boolean", "description": "type openai only (rejected for anthropic): send \"reasoning_split\": true on every request — needed for MiniMax-compatible backends to separate thinking from the answer. The provider proxy adds it too." }
        }
      },
      "Schedule": {
        "type": "object",
        "properties": {
          "slug":     { "type": "string" },
          "cron":     { "type": "string", "example": "30 21 * * 0-4" },
          "prompt":   { "type": "string" },
          "runs":     { "type": "integer" },
          "last_run": { "type": "integer", "format": "int64", "description": "Unix milliseconds" }
        }
      },
      "MemorySearchResult": {
        "type": "object",
        "properties": {
          "total":     { "type": "integer" },
          "returned":  { "type": "integer" },
          "skip":      { "type": "integer" },
          "limit":     { "type": "integer" },
          "results":   { "type": "array", "items": { "$ref": "#/components/schemas/MemoryEntry" } }
        }
      },
      "MemoryEntry": {
        "type": "object",
        "properties": {
          "slug":       { "type": "string" },
          "cwd":        { "type": "string", "description": "Project path, or \"<global>\" for a global memory" },
          "content":    { "type": "string", "description": "Omitted when include_content=false" },
          "score":      { "type": "number", "description": "Relevance (search mode only; higher = more relevant)" },
          "created_at": { "type": "integer", "format": "int64", "description": "Unix milliseconds" },
          "updated_at": { "type": "integer", "format": "int64", "description": "Unix milliseconds" }
        }
      },
      "SessionMeta": {
        "type": "object",
        "properties": {
          "id":             { "type": "string", "format": "uuid" },
          "cwd":            { "type": "string" },
          "name":           { "type": "string" },
          "model":          { "type": "string" },
          "thinking":       { "type": "string" },
          "compact_offset": { "type": "integer" },
          "compact_count":  { "type": "integer" },
          "stats":          { "$ref": "#/components/schemas/SessionStats" },
          "created_at":     { "type": "string", "format": "date-time" },
          "last_active_at": { "type": "string", "format": "date-time" }
        }
      },
      "SessionDetail": {
        "allOf": [
          { "$ref": "#/components/schemas/SessionMeta" },
          {
            "type": "object",
            "properties": {
              "max_iterations": { "type": "integer" },
              "channels": { "type": "array", "items": { "type": "object", "properties": { "type": { "type": "string", "example": "slack" }, "id": { "type": "string", "example": "C0123ABC" }, "name": { "type": "string", "example": "#producto-y", "description": "Readable name: #channel, @person for a DM, the id when unknown." } } }, "description": "External conversations the live session listens to. Omitted when none (always for a persisted session: channels are never stored)." },
              "subagents": { "type": "array", "items": { "type": "string" }, "description": "Names of the sub-agents the live session has running, in launch order (e.g. scorpion-hero). Omitted when none and for a persisted session. Kept up to date by the subagent_start and subagent_stop events." },
              "tasks": { "type": "array", "description": "The background tasks (Bash commands run with background:true) the live session has running, in launch order. Omitted when none.", "items": { "type": "object", "properties": { "name": { "type": "string", "example": "gnarly-build" }, "pid": { "type": "integer" }, "log": { "type": "string", "description": "Temp file that receives the task's stdout and stderr." }, "started_at": { "type": "string", "format": "date-time" } } } },
              "missing_profiles": { "type": "array", "items": { "type": "string" }, "description": "Profiles the session is bound to that are not registered right now: skipped (the session works without them), names kept. Omitted when none." },
              "model_fallback": {
                "type": "object",
                "description": "Present only when the session was reopened (resume or fork) on a DIFFERENT model than it was saved with, because the saved model's provider was unavailable (disconnected, credentials removed, model retired). 'model' is then the model it runs on now — and is saved with from now on, so the session does not flip back by itself when the provider returns. Omitted in the normal case.",
                "properties": {
                  "from": { "type": "string", "description": "provider/model the session was saved with and could not use", "example": "claude-oauth/claude-opus-5-5" },
                  "to":   { "type": "string", "description": "provider/model it runs on now", "example": "minimax/MiniMax-M3" },
                  "reason": { "type": "string", "description": "why 'from' was unusable" }
                }
              }
            }
          }
        ]
      },
      "SessionStats": {
        "type": "object",
        "properties": {
          "input_tokens":    { "type": "integer" },
          "output_tokens":   { "type": "integer" },
          "cache_read":      { "type": "integer" },
          "cache_write":     { "type": "integer" },
          "cost_usd":        { "type": "number" },
          "context_usage":   { "type": "number", "description": "0.0–1.0" },
          "context_window":  { "type": "integer" }
        }
      },
      "SessionInfo": {
        "type": "object",
        "properties": {
          "version":       { "type": "string" },
          "session":       { "$ref": "#/components/schemas/SessionDetail" },
          "mcp_connected": { "type": "integer" },
          "schedule_count":{ "type": "integer" },
          "os":            { "type": "string", "example": "darwin" },
          "arch":          { "type": "string", "example": "arm64" },
          "terminal":      { "type": "string", "example": "Ghostty", "description": "The terminal the session runs in, when the server's agent runs in one (the TUI); omitted otherwise." },
          "busy":          { "type": "boolean" },
          "queue_depth":   { "type": "integer", "description": "How many prompts wait behind the running turn (the length of queue)." },
          "queue": {
            "type": "array",
            "description": "The prompts waiting behind the running turn, in the order they will run (the next one first). Always an array. The prompt being processed is not in it: a prompt leaves the queue when its turn starts. It is a snapshot. Texts are returned in full; what to show, and how much, is the client's decision.",
            "items": { "$ref": "#/components/schemas/QueuedPrompt" }
          }
        }
      },
      "QueuedPrompt": {
        "type": "object",
        "properties": {
          "text":         { "type": "string", "description": "Exactly what the model will receive, in full (a skill's body, a long message)." },
          "display_text": { "type": "string", "description": "What a frontend should show instead of text (\"Skill:release\", \"subagent:kano reply (12 lines)\"); omitted when text itself is what to show." },
          "origin":       { "type": "string", "example": "slack", "description": "The KIND of where the prompt came from, a plain word: user (when none was set), acp, herdr, slack, telegram, colleague, subagent, task, schedule, or a caller's own. Its data is origin_attrs." },
          "origin_attrs": { "type": "object", "additionalProperties": { "type": "string" }, "example": { "conversation": "C0456", "thread": "1700000000.000100", "user": "U01" }, "description": "The rest of the origin, as named attributes (Slack: conversation, thread, user; Telegram: conversation, chat, user; colleague: conversation, from, reply; subagent: name, result; task: name, exit|killed, log; schedule: slug, from — or schedule on a channel origin). Omitted when there are none." },
          "images":       { "type": "integer", "description": "How many images the prompt carries (their bytes are not listed)." },
          "queued_at":    { "type": "string", "format": "date-time", "description": "When the prompt arrived, in UTC." }
        }
      },
      "ContextBreakdown": {
        "type": "object",
        "properties": {
          "system":           { "type": "integer", "description": "Estimated system prompt tokens" },
          "tools":            { "type": "integer", "description": "Estimated tool schema tokens" },
          "conversation":     { "type": "integer", "description": "Estimated conversation tokens" },
          "free_space":       { "type": "integer" },
          "estimated_total":  { "type": "integer" },
          "last_real_total":  { "type": "integer", "description": "Actual token count from last API response" },
          "context_window":   { "type": "integer" }
        }
      },
      "CreateSessionRequest": {
        "type": "object",
        "required": ["model"],
        "properties": {
          "model": { "type": "string", "example": "claude-oauth/claude-opus-4-8" },
          "cwd":   { "type": "string" },
          "name":  { "type": "string" },
          "profiles": { "type": "array", "items": { "type": "string" }, "description": "Bind the session to the agent's registered profiles by name (e.g. \"slack\") — their directives and tools apply to it. The names are persisted: every later open of the session, by any client, re-applies whichever are registered then. Unknown name → 400." },
          "directives": { "type": "array", "items": { "type": "string" }, "description": "Instruction text for THIS session's system prompt only, after the agent's and the enabled profiles'. Not stored: pass it again on every open that should carry it." },
          "channels": { "type": "array", "items": { "type": "object", "required": ["type", "ref"], "properties": { "type": { "type": "string", "example": "slack" }, "ref": { "type": "string", "example": "producto-y", "description": "Conversation id, or a name/person the channel resolves (Slack: C…/G…/D… id, U… user id for their DM, or a channel name with or without #)." } } }, "description": "External conversations this session listens to while it is open: their messages for it (Slack: mentions in a channel, every message in a DM) become prompts with origin <type> and origin_attrs.conversation = <id>, and the turns they start are posted back there. The channel's tools and system-prompt section are added. Never persisted. One conversation, one live session (across processes): taken → 409; unknown type (no such channel registered, e.g. no Slack login) or unresolvable ref → 400." }
        }
      },
      "PromptRequest": {
        "type": "object",
        "required": ["text"],
        "properties": {
          "text":   { "type": "string" },
          "images": { "type": "array", "items": { "$ref": "#/components/schemas/ImageData" } },
          "origin": { "type": "string", "example": "user", "description": "Where the prompt came from: its KIND, a plain word — \"user\" (the default: the person at the session), a frontend's name (\"acp\") or your own. Not parsed: \"user:gus@x\" is that whole word. Its data goes in origin_attrs. Both are stored with the message (meta.origin, meta.origin_attrs), echoed on received_prompt/follow_up_start, and what the model reads as the prompt's envelope: <origin type=\"<origin>\" k=\"v\"…>." },
          "origin_attrs": { "type": "object", "additionalProperties": { "type": "string" }, "example": { "id": "gus@kaiban.io" }, "description": "Named attributes of the origin. Keys are lower-case identifiers (a-z, 0-9, _; at most 32; never \"type\"): any other key is a 400 naming it. Values lose control characters and are capped at 200 characters before they are stored, so what is stored and echoed is what the model reads. An empty name or value is not set." }
        }
      },
      "AskResponse": {
        "type": "object",
        "properties": {
          "text": { "type": "string", "description": "Final assistant response text" }
        }
      },
      "ErrorResponse": {
        "type": "object",
        "properties": {
          "error": {
            "type": "object",
            "properties": {
              "message": { "type": "string" },
              "details": { "type": "object", "additionalProperties": true }
            },
            "required": ["message"]
          }
        }
      },
      "ImageData": {
        "type": "object",
        "properties": {
          "mime_type": { "type": "string", "example": "image/png" },
          "base64":    { "type": "string", "description": "Base64-encoded image data" }
        }
      },
      "CommandDef": {
        "type": "object",
        "properties": {
          "name":        { "type": "string" },
          "description": { "type": "string" },
          "params":      { "type": "array", "items": { "$ref": "#/components/schemas/ParamDef" } }
        }
      },
      "ToolDef": {
        "type": "object",
        "properties": {
          "name":         { "type": "string", "example": "Bash" },
          "description":  { "type": "string" },
          "input_schema": { "type": "object", "description": "JSON Schema for the tool's input arguments", "additionalProperties": true }
        }
      },
      "ParamDef": {
        "type": "object",
        "properties": {
          "name":     { "type": "string" },
          "type":     { "type": "string" },
          "required": { "type": "boolean" },
          "values":   { "type": "array", "items": { "type": "string" } },
          "unavailable": { "type": "object", "additionalProperties": { "type": "string" }, "description": "model command only: why each active provider missing from values has no models right now (loading, not responding, or its own error), by provider name. The call never waits for a provider." }
        }
      },
      "ExecCommandRequest": {
        "type": "object",
        "required": ["command"],
        "properties": {
          "command": { "type": "string", "example": "compact", "enum": ["compact","reset","rename","model","thinking","max-iter","export","import","skill:<name>"] },
          "params":  { "type": "object", "additionalProperties": true }
        }
      },
      "Message": {
        "type": "object",
        "properties": {
          "role":  { "type": "string", "enum": ["user","assistant"] },
          "parts": { "type": "array", "items": { "type": "object" } },
          "meta":  { "type": "object", "description": "Present only when something is set: origin (the kind of where a prompt came from) and origin_attrs (its data), display, is_compaction, is_system_generated." },
          "created_at": { "type": "string", "format": "date-time", "description": "When the message was added to the log (UTC, millisecond precision). Absent in messages written before v0.109.0. Never sent to the model." }
        }
      }
    }
  }
}`
