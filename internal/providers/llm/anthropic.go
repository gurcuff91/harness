package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gurcuff91/harness/types"
)

// ── AnthropicTool ────────────────────────────────────────────────────────

type AnthropicTool struct {
	Name                string                 `json:"name"`
	Description         string                 `json:"description"`
	InputSchema         json.RawMessage        `json:"input_schema"`
	EagerInputStreaming bool                   `json:"eager_input_streaming,omitempty"`
	CacheControl        *AnthropicCacheControl `json:"cache_control,omitempty"`
}

// AnthropicCacheControl marks content blocks for Anthropic prompt caching.
type AnthropicCacheControl struct {
	Type string `json:"type"`
}

// Keep unexported alias for internal use
type anthropicCache = AnthropicCacheControl

// ── AnthropicRequest ─────────────────────────────────────────────────────

// AnthropicRequest extends types.Request with Anthropic-specific fields.
// Built by each Anthropic provider before calling DoAnthropicStream.
// Allows providers to pre-resolve thinking config and wire messages using
// authoritative data (ModelMeta, OAuth stealth, cache_control, etc.)
// while sharing a single streaming implementation.
type AnthropicRequest struct {
	*types.Request

	// Pre-resolved thinking config from ModelMeta.
	// nil = DoAnthropicStream resolves internally via string heuristic.
	ThinkingConfig *ThinkingConfig

	// Pre-built wire messages (Anthropic JSON format).
	// nil = DoAnthropicStream builds from Request.Messages via TranslateMessageToAnthropic.
	WireMessages []json.RawMessage

	// Pre-built system blocks (supports cache_control, multiple blocks, etc.)
	// nil = DoAnthropicStream uses Request.SystemPrompt as plain string.
	SystemBlocks []map[string]any

	// Pre-built tools (supports cache_control, eager_input_streaming, name mapping, etc.)
	// nil = DoAnthropicStream builds from Request.Tools with AnthropicTool defaults.
	Tools []AnthropicTool

	// UnmapTool reverses tool name mapping on response (e.g. MCP stealth).
	// nil = no mapping (tool names passed through as-is).
	UnmapTool func(string) string
}

// ── DoAnthropicStream ────────────────────────────────────────────────────

// DoAnthropicStream sends a streaming request to the Anthropic Messages API.
// Accepts an AnthropicRequest that may carry pre-built wire messages, system blocks,
// tools, and thinking config — allowing each provider to customize without
// duplicating the HTTP + SSE parsing logic.
func DoAnthropicStream(ctx context.Context, client *http.Client, apiURL, apiKey string,
	req *AnthropicRequest, extraHeaders map[string]string,
	cb types.StreamCallback) (*types.Response, error) {

	// ── Thinking config ──────────────────────────────────────────────────
	var thinkingFull ThinkingConfig
	if req.ThinkingConfig != nil {
		thinkingFull = *req.ThinkingConfig // authoritative — from ModelMeta
	} else {
		thinkingFull, _ = BuildAnthropicThinkingFull(req.Model, req.ThinkingLevel, req.MaxTokens)
	}

	// ── Tools ────────────────────────────────────────────────────────────
	tools := req.Tools
	if tools == nil {
		tools = defaultAnthropicTools(req.Request.Tools)
	}

	// ── System ───────────────────────────────────────────────────────────
	var system any
	if req.SystemBlocks != nil {
		system = req.SystemBlocks
	} else {
		system = req.SystemPrompt
	}

	// ── Wire messages ────────────────────────────────────────────────────
	wireMsgs := req.WireMessages
	if wireMsgs == nil {
		wireMsgs = make([]json.RawMessage, 0, len(req.Messages))
		for _, m := range req.Messages {
			for _, w := range TranslateMessageToAnthropic(m) {
				wireMsgs = append(wireMsgs, w)
			}
		}
	}

	// ── Build body ───────────────────────────────────────────────────────
	body := map[string]any{
		"model":      req.Model,
		"max_tokens": thinkingFull.MaxTokens,
		"system":     system,
		"messages":   wireMsgs,
		"tools":      tools,
		"stream":     true,
		"thinking":   thinkingFull.Thinking,
	}
	if thinkingFull.OutputConfig != nil {
		body["output_config"] = thinkingFull.OutputConfig
	}

	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	// ── HTTP request ─────────────────────────────────────────────────────
	httpReq, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	// Apply extra headers first — they may override defaults (e.g. OAuth uses Authorization instead of x-api-key)
	for k, v := range extraHeaders {
		httpReq.Header.Set(k, v)
	}
	// Only set x-api-key if Authorization is not already set (OAuth providers set Authorization: Bearer)
	if httpReq.Header.Get("Authorization") == "" && apiKey != "" {
		httpReq.Header.Set("x-api-key", apiKey)
	}

	httpResp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(httpResp.Body)
		return nil, types.NewProviderAPIError("anthropic", httpResp.StatusCode, b)
	}

	unmapTool := req.UnmapTool
	if unmapTool == nil {
		unmapTool = func(s string) string { return s }
	}
	return ParseAnthropicStream(ctx, httpResp.Body, cb, unmapTool)
}

// defaultAnthropicTools converts types.ToolDef slice to AnthropicTool slice.
func defaultAnthropicTools(defs []types.ToolDef) []AnthropicTool {
	tools := make([]AnthropicTool, len(defs))
	for i, t := range defs {
		tools[i] = AnthropicTool{
			Name: t.Name, Description: t.Description, InputSchema: t.InputSchema,
		}
	}
	return tools
}

// ErrRefused is the sentinel for a request the model REFUSED to process: the
// stream completed cleanly but with stop_reason "refusal" (Anthropic's safety
// classifiers — today the "cyber" category — flag the conversation and the model
// produces nothing). It is deterministic for a given history, so it is neither
// transient (never retried) nor a normal answer (never persisted).
var ErrRefused = errors.New("model refused the request")

// RefusalError carries what Anthropic reported about a refusal. It wraps
// ErrRefused (errors.Is) and reads as the message the user is shown, ending with
// a hint: the refusal is a property of the provider's filters, and harness is
// multi-provider, so switching model is the way out of a session that keeps
// being refused (verified: the same history that Claude refuses is answered by
// MiniMax and Codex).
type RefusalError struct {
	Category    string // e.g. "cyber"; empty if Anthropic gave none
	Explanation string // Anthropic's own wording, verbatim; may be empty
}

// RefusalHint is the closing line of every refusal error.
const RefusalHint = "Hint: try another provider — /model, or --model provider/model."

func (e *RefusalError) Error() string {
	var b strings.Builder
	b.WriteString(ErrRefused.Error())
	if e.Category != "" {
		b.WriteString(" (" + e.Category + ")")
	}
	if e.Explanation != "" {
		b.WriteString(": " + e.Explanation)
	}
	b.WriteString("\n" + RefusalHint)
	return b.String()
}

func (e *RefusalError) Unwrap() error { return ErrRefused }

func ParseAnthropicStream(ctx context.Context, body io.Reader, cb types.StreamCallback, unmapTool func(string) string) (*types.Response, error) {
	emit := func(e types.StreamEvent) {
		if cb != nil {
			cb(e)
		}
	}

	resp := &types.Response{}
	var thinkingBuf string     // accumulated thinking content
	var lastThinkingSig string // last thinking block signature

	type blockState struct {
		blockType string
		text      string
		thinking  string
		signature string
		toolID    string
		toolName  string
		toolJSON  string
	}
	blocks := make(map[int]*blockState)

	var sawMessageStop bool
	var refusal *RefusalError // set by a message_delta with stop_reason "refusal"
	sseCh, sseErr := ParseSSE(ctx, body)
	for sse := range sseCh {
		if sse.Event == "error" {
			emit(types.StreamEvent{Type: types.StreamError, Delta: sse.Data})
			return nil, fmt.Errorf("stream error: %s", sse.Data)
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(sse.Data), &event); err != nil {
			continue
		}

		switch event["type"].(string) {
		case "message_start":
			if msg, ok := event["message"].(map[string]any); ok {
				if u, ok := msg["usage"].(map[string]any); ok {
					resp.Usage.InputTokens = jsonInt(u, "input_tokens")
					resp.Usage.OutputTokens = jsonInt(u, "output_tokens")
					resp.Usage.CacheRead = jsonInt(u, "cache_read_input_tokens")
					resp.Usage.CacheWrite = jsonInt(u, "cache_creation_input_tokens")
				}
			}
		case "content_block_start":
			idx := jsonInt(event, "index")
			cb2, _ := event["content_block"].(map[string]any)
			bt, _ := cb2["type"].(string)
			bs := &blockState{blockType: bt}
			blocks[idx] = bs
			switch bt {
			case "tool_use":
				bs.toolID = ToolIDFor(cb2["id"].(string))
				bs.toolName = unmapTool(jsonStr(cb2, "name"))
				emit(types.StreamEvent{Type: types.StreamToolStart, ToolID: bs.toolID, ToolName: bs.toolName})
			case "thinking":
				// Adaptive thinking may deliver content in block_start (summarized display)
				if t, ok := cb2["thinking"].(string); ok && t != "" {
					bs.thinking = t
					emit(types.StreamEvent{Type: types.StreamThinkingDelta, Delta: t})
				}
				if sig, ok := cb2["signature"].(string); ok {
					bs.signature = sig
				}
			case "redacted_thinking":
				// Adaptive thinking may return redacted blocks (signature only)
				bs.blockType = "thinking" // treat as thinking for stop handling
				if sig, ok := cb2["data"].(string); ok {
					bs.signature = sig
				}
				// Emit a minimal thinking delta so the renderer shows the thinking indicator
				emit(types.StreamEvent{Type: types.StreamThinkingDelta, Delta: "[thinking]"})
			}
		case "content_block_delta":
			idx := jsonInt(event, "index")
			bs := blocks[idx]
			if bs == nil {
				continue
			}
			delta, _ := event["delta"].(map[string]any)
			switch delta["type"].(string) {
			case "text_delta":
				text, _ := delta["text"].(string)
				bs.text += text
				emit(types.StreamEvent{Type: types.StreamTextDelta, Delta: text})
			case "thinking_delta":
				thinking, _ := delta["thinking"].(string)
				bs.thinking += thinking
				emit(types.StreamEvent{Type: types.StreamThinkingDelta, Delta: thinking})
			case "signature_delta":
				sig, _ := delta["signature"].(string)
				bs.signature += sig
			case "input_json_delta":
				partial, _ := delta["partial_json"].(string)
				bs.toolJSON += partial
				emit(types.StreamEvent{Type: types.StreamToolDelta, ToolID: bs.toolID, ToolName: bs.toolName, Delta: partial})
			}
		case "content_block_stop":
			idx := jsonInt(event, "index")
			bs := blocks[idx]
			if bs == nil {
				continue
			}
			switch bs.blockType {
			case "text":
				if resp.Text != "" {
					resp.Text += "\n"
				}
				resp.Text += bs.text
			case "thinking":
				if thinkingBuf != "" {
					thinkingBuf += "\n"
				}
				thinkingBuf += bs.thinking
				if bs.signature != "" {
					lastThinkingSig = bs.signature
				}
			case "tool_use":
				input := json.RawMessage(bs.toolJSON)
				if len(input) == 0 {
					input = json.RawMessage("{}")
				} else if !json.Valid(input) {
					// Model streamed malformed JSON (e.g. missing key before a
					// value). Wrap raw content so store.AddMessage never fails
					// with a MarshalJSON error. agent/tools.Registry.Run detects
					// this wrapper (types.IsRawWrapper) and fails the call with
					// a clean, actionable "malformed tool-call arguments"
					// message before ever reaching the tool's own Execute.
					raw, _ := json.Marshal(bs.toolJSON)
					input = json.RawMessage(`{"` + types.RawWrapperKey + `":` + string(raw) + `}`)
				}
				// bs.toolID was already canonicalized at block_start (see
				// the ToolIDFor call there), so the store persists a shape
				// every provider accepts on resume. Deterministic: same
				// native ID always maps to the same canonical ID, so
				// tool_use ↔ tool_result correlation survives across
				// sessions and providers.
				resp.ToolCalls = append(resp.ToolCalls, types.ToolCall{
					ID: bs.toolID, Name: bs.toolName, Input: input,
				})
				emit(types.StreamEvent{Type: types.StreamToolEnd, ToolID: bs.toolID, ToolName: bs.toolName, ToolArgs: input})
			}
			delete(blocks, idx)
		case "message_delta":
			if d, ok := event["delta"].(map[string]any); ok && jsonStr(d, "stop_reason") == "refusal" {
				refusal = &RefusalError{}
				if sd, ok := d["stop_details"].(map[string]any); ok {
					refusal.Category = jsonStr(sd, "category")
					refusal.Explanation = jsonStr(sd, "explanation")
				}
			}
			if u, ok := event["usage"].(map[string]any); ok {
				resp.Usage.OutputTokens = jsonInt(u, "output_tokens")
				resp.Usage.CacheRead = jsonInt(u, "cache_read_input_tokens")
				resp.Usage.CacheWrite = jsonInt(u, "cache_creation_input_tokens")
			}
		case "message_stop":
			sawMessageStop = true
			emit(types.StreamEvent{Type: types.StreamUsage, InputTokens: resp.Usage.InputTokens,
				OutputTokens: resp.Usage.OutputTokens, CacheRead: resp.Usage.CacheRead,
				CacheWrite: resp.Usage.CacheWrite})
			emit(types.StreamEvent{Type: types.StreamDone})
		}
	}

	// The channel closing is not by itself proof the response is complete —
	// see ParseSSE's errFn doc comment. A dropped connection mid-stream (e.g.
	// while a tool_use block's arguments were still being sent) used to fall
	// through here silently: sseCh just stops yielding events, the loop above
	// exits normally, and this function returned resp, nil as if the model
	// had genuinely finished — with whatever partial content had arrived by
	// then (often missing the very tool_use the model was mid-way through),
	// no error, no signal to the caller that anything went wrong. The turn
	// then looked "done" with no tool calls to run, and the UI was left
	// showing the last event that DID arrive (typically EventToolStart) with
	// nothing ever resolving it. Both checks below turn that into a real
	// error, which flows through the SAME path any other stream error
	// already does (runStream returns it to promptSync, which emits
	// EventError) — no changes needed anywhere else in the call chain.
	if err := sseErr(); err != nil {
		return nil, fmt.Errorf("stream connection lost: %w", err)
	}
	if !sawMessageStop {
		return nil, fmt.Errorf("stream ended unexpectedly before completion (no message_stop received) — the connection likely dropped mid-response")
	}

	// A refusal is a complete, well-formed stream — so it is only recognised here,
	// once the stream is known to have ended properly. It is returned as an error,
	// never as an (empty) assistant message: nothing is retried or stored.
	if refusal != nil {
		return nil, refusal
	}

	resp.Message = types.NewAssistantToolCallMessage(resp.Text, thinkingBuf, lastThinkingSig, resp.ToolCalls)
	return resp, nil
}

// TranslateMessageToAnthropic converts a types.Message to Anthropic wire format.
func TranslateMessageToAnthropic(msg types.Message) []json.RawMessage {
	switch msg.Role {
	case types.RoleUser:
		var content []map[string]any
		for _, p := range msg.Parts {
			if p.ToolResult != nil {
				// Build content array: text + optional images
				var resultContent []map[string]any
				if p.ToolResult.Output != "" {
					resultContent = append(resultContent, map[string]any{"type": "text", "text": p.ToolResult.Output})
				}
				for _, img := range p.ToolResult.Images {
					resultContent = append(resultContent, map[string]any{
						"type":   "image",
						"source": map[string]string{"type": "base64", "media_type": img.MimeType, "data": img.Base64},
					})
				}
				// Anthropic rejects a tool_result with empty content (especially when
				// is_error is true). Guarantee at least one text block.
				if len(resultContent) == 0 {
					text := "(no output)"
					if p.ToolResult.IsErr {
						text = "(tool failed with no output)"
					}
					resultContent = append(resultContent, map[string]any{"type": "text", "text": text})
				}
				block := map[string]any{
					"type": "tool_result", "tool_use_id": p.ToolResult.ID, "content": resultContent,
				}
				if p.ToolResult.IsErr {
					block["is_error"] = true
				}
				content = append(content, block)
			} else if p.Image != nil {
				content = append(content, map[string]any{
					"type":   "image",
					"source": map[string]string{"type": "base64", "media_type": p.Image.MimeType, "data": p.Image.Base64},
				})
			} else if p.Text != "" {
				content = append(content, map[string]any{"type": "text", "text": p.Text})
			}
		}
		d, _ := json.Marshal(map[string]any{"role": "user", "content": content})
		return []json.RawMessage{d}

	case types.RoleAssistant:
		var content []map[string]any
		for _, p := range msg.Parts {
			if p.Thinking != nil && p.Thinking.OpenAIItemID != "" {
				// Reasoning a Responses backend issued (sessions stored before
				// v0.147.2 hold its encrypted payload in Signature): not
				// Anthropic's, its signature would be refused. Left out.
				continue
			} else if p.Thinking != nil {
				block := map[string]any{"type": "thinking", "thinking": p.Thinking.Content}
				if p.Thinking.Signature != "" {
					block["signature"] = p.Thinking.Signature
				}
				content = append(content, block)
			} else if p.Text != "" {
				content = append(content, map[string]any{"type": "text", "text": p.Text})
			} else if p.ToolCall != nil {
				content = append(content, map[string]any{
					"type": "tool_use", "id": p.ToolCall.ID,
					"name": p.ToolCall.Name, "input": json.RawMessage(p.ToolCall.Input),
				})
			}
		}
		d, _ := json.Marshal(map[string]any{"role": "assistant", "content": content})
		return []json.RawMessage{d}
	}
	return nil
}

// ThinkingConfig holds the thinking block config and optional top-level output_config.
// output_config must be set at the request body level, not inside thinking.
type ThinkingConfig struct {
	Thinking     map[string]any // goes in body["thinking"]
	OutputConfig map[string]any // goes in body["output_config"] (adaptive only)
	MaxTokens    int
}

func BuildAnthropicThinking(model, level string, maxTokens int) (map[string]any, int) {
	cfg, _ := BuildAnthropicThinkingFull(model, level, maxTokens)
	return cfg.Thinking, cfg.MaxTokens
}

// BuildAnthropicThinkingFull returns full thinking config including output_config.
func BuildAnthropicThinkingFull(model, level string, maxTokens int) (ThinkingConfig, error) {
	// isAdaptiveOnly models (opus-5 family, "4-7") have dropped legacy
	// thinking.type "disabled"/"enabled" support entirely — same fix as
	// buildThinkingConfig's own legacyOK parameter, just name-heuristic
	// based here since this path (no ModelMeta available) is only a
	// fallback; the real production path (BuildAnthropicThinkingFromMeta)
	// uses the API-reported ThinkingLegacy field directly.
	if level == "" || level == "off" {
		if !isAdaptiveOnly(model) {
			return ThinkingConfig{
				Thinking:  map[string]any{"type": "disabled"},
				MaxTokens: maxTokens,
			}, nil
		}
		cfg := ThinkingConfig{Thinking: map[string]any{"type": "adaptive"}, MaxTokens: maxTokens, OutputConfig: map[string]any{"effort": "low"}}
		if cfg.MaxTokens < 16000 {
			cfg.MaxTokens = 16000
		}
		return cfg, nil
	}
	if isAdaptive(model) {
		cfg := ThinkingConfig{
			Thinking:  map[string]any{"type": "adaptive"},
			MaxTokens: maxTokens,
		}
		if maxTokens < 16000 {
			cfg.MaxTokens = 16000
		}
		// output_config is TOP-LEVEL in the request body, not inside
		// thinking. No ModelMeta available on this fallback path (see
		// this function's own doc comment), so no real per-model
		// capability data to validate against — pass the level through
		// as-is (including "max", now one of harness's universal levels)
		// and let the provider's own 400 surface if this specific model
		// genuinely doesn't support it. The real production path
		// (BuildAnthropicThinkingFromMeta → resolveAnthropicEffort)
		// degrades silently using actual API-reported capability instead.
		if level != "" {
			cfg.OutputConfig = map[string]any{"effort": level}
		}
		return cfg, nil
	}
	// Legacy budget_tokens for non-adaptive models — "max" has no legacy
	// budget-based equivalent, collapses to the same ceiling "xhigh" uses.
	budget := map[string]int{"low": 2048, "medium": 5000, "high": 10240, "xhigh": 32000, "max": 32000}
	b, ok := budget[level]
	if !ok {
		b = 10240
	}
	if maxTokens <= b {
		maxTokens = b + 8192
	}
	return ThinkingConfig{
		Thinking:  map[string]any{"type": "enabled", "budget_tokens": b},
		MaxTokens: maxTokens,
	}, nil
}

func IsAdaptiveThinking(model string) bool { return isAdaptive(model) }

func isAdaptive(model string) bool {
	return isAdaptiveRecommended(model) || isAdaptiveOnly(model)
}

func isAdaptiveOnly(model string) bool {
	return containsStr(model, "4-7") || containsStr(model, "opus-5")
}

func isAdaptiveRecommended(model string) bool {
	return containsStr(model, "4-6") || containsStr(model, "4-5") ||
		containsStr(model, "4.5") || containsStr(model, "4.6") || containsStr(model, "4.7")
}

func containsStr(s, sub string) bool { return bytes.Contains([]byte(s), []byte(sub)) }

func jsonInt(m map[string]any, key string) int    { v, _ := m[key].(float64); return int(v) }
func jsonStr(m map[string]any, key string) string { v, _ := m[key].(string); return v }

// BuildAnthropicThinkingFromMeta builds thinking config using authoritative ModelMeta.
// Eliminates version-string heuristics — uses capabilities reported by the API.
func BuildAnthropicThinkingFromMeta(meta *types.ModelMeta, level string, maxTokens int) ThinkingConfig {
	if meta == nil {
		cfg, _ := BuildAnthropicThinkingFull("", level, maxTokens)
		return cfg
	}
	// legacyOK: whether this model still accepts the old thinking.type
	// "disabled"/"enabled" shape at all. Some models (confirmed live:
	// opus-5-5, opus-5, sonnet-5, fable-5, opus-4-8/4-7 — all report
	// ThinkingAdaptive=true, ThinkingLegacy=false) have DROPPED legacy
	// support entirely: "off" (level=="off"/"") used to unconditionally
	// send {"type":"disabled"}, which these models now reject outright
	// with a 400 ("\"thinking.type.disabled\" is not supported for this
	// model. Use \"thinking.type.adaptive\" and \"output_config.effort\"
	// to control thinking behavior.") — found live via a real compaction
	// call against claude-opus-5-5 (compaction's own request never sets
	// ThinkingLevel, so it lands here as ""), but the bug affects ANY
	// "off"/no-thinking-level request against these models, not just
	// compaction. See buildThinkingConfig's own comment for the fix.
	legacyOK := meta.ThinkingLegacy || !meta.ThinkingAdaptive
	cfg, _ := buildThinkingConfig(meta.ThinkingAdaptive, legacyOK, level, maxTokens, meta.EffortLevels)
	return cfg
}

// anthropicEffortOrder is harness's universal thinking levels, weakest to
// strongest, restricted to the ones that map to Anthropic's own effort
// concept (excludes "off", handled separately by the legacyOK branch).
var anthropicEffortOrder = []string{"low", "medium", "high", "xhigh", "max"}

// resolveAnthropicEffort picks the wire-level effort string to actually
// send for a requested level, given this model's real, API-reported
// EffortLevels (see types.ModelMeta.EffortLevels' doc comment). Mirrors
// Claude Code's own documented behavior for an unsupported level: fall
// back SILENTLY to the highest supported level at or below the request —
// never reject the request, never silently upgrade past what was asked.
//
// levels == nil (provider reported nothing, e.g. called via the
// no-ModelMeta fallback path) means "unknown" — returns level unchanged,
// same as before this function existed, since there's nothing to validate
// against. A level absent from a non-nil map counts as unsupported (false),
// consistent with the EffortLevels doc comment.
func resolveAnthropicEffort(level string, levels map[string]bool) string {
	if levels == nil {
		return level
	}
	idx := -1
	for i, l := range anthropicEffortOrder {
		if l == level {
			idx = i
			break
		}
	}
	if idx == -1 {
		return level // not one of our known levels — pass through as-is
	}
	for i := idx; i >= 0; i-- {
		if levels[anthropicEffortOrder[i]] {
			return anthropicEffortOrder[i]
		}
	}
	// Nothing at or below the requested level is supported — every
	// adaptive model accepts at least "low" in practice (confirmed live
	// across the whole catalog), so this is intentionally unreachable in
	// normal operation; returning the original level rather than panicking
	// or erroring keeps this function total.
	return level
}

// buildThinkingConfig builds the wire thinking config. legacyOK reports
// whether {"type":"disabled"}/{"type":"enabled"} are still valid shapes for
// this model — false for adaptive-only models (ThinkingAdaptive=true,
// ThinkingLegacy=false), which reject "disabled" entirely and must express
// "no/minimal thinking" as {"type":"adaptive","effort":"low"} instead (the
// lowest effort Anthropic supports — confirmed live to work as the
// closest equivalent to "off" these models allow). effortLevels is this
// model's real, API-reported per-level support (nil when unknown — see
// resolveAnthropicEffort).
func buildThinkingConfig(adaptive, legacyOK bool, level string, maxTokens int, effortLevels map[string]bool) (ThinkingConfig, error) {
	if level == "" || level == "off" {
		if legacyOK {
			return ThinkingConfig{Thinking: map[string]any{"type": "disabled"}, MaxTokens: maxTokens}, nil
		}
		// Adaptive-only model with no legacy fallback: "disabled" isn't a
		// valid shape at all, so degrade to the lowest adaptive effort
		// instead of erroring — closest available equivalent to "off".
		cfg := ThinkingConfig{Thinking: map[string]any{"type": "adaptive"}, MaxTokens: maxTokens, OutputConfig: map[string]any{"effort": "low"}}
		if cfg.MaxTokens < 16000 {
			cfg.MaxTokens = 16000
		}
		return cfg, nil
	}
	if adaptive {
		cfg := ThinkingConfig{Thinking: map[string]any{"type": "adaptive"}, MaxTokens: maxTokens}
		if cfg.MaxTokens < 16000 {
			cfg.MaxTokens = 16000
		}
		if level != "" {
			cfg.OutputConfig = map[string]any{"effort": resolveAnthropicEffort(level, effortLevels)}
		}
		return cfg, nil
	}
	// Legacy budget_tokens for non-adaptive models — "max" has no legacy
	// budget-based equivalent (effort is an adaptive-only concept), so it
	// collapses to the same generous legacy ceiling "xhigh" already used.
	budget := map[string]int{"low": 2048, "medium": 5000, "high": 10240, "xhigh": 32000, "max": 32000}
	b, ok := budget[level]
	if !ok {
		b = 10240
	}
	if maxTokens <= b {
		maxTokens = b + 8192
	}
	return ThinkingConfig{Thinking: map[string]any{"type": "enabled", "budget_tokens": b}, MaxTokens: maxTokens}, nil
}
