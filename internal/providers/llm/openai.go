package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/gurcuff91/harness/types"
	"io"
	"net/http"
	"strings"
)

// OpenAIRequest wraps types.Request for OpenAI-compatible providers.
// Embed and extend when provider-specific overrides are needed.
type OpenAIRequest struct {
	*types.Request
	// ReasoningSplit, when true, adds "reasoning_split": true to the request.
	// MiniMax uses this to emit thinking via the separate reasoning_content
	// field (which we already parse) instead of inline <think> tags.
	ReasoningSplit bool
	// AllowCleanEOF permits providers whose SSE implementation omits the
	// OpenAI-compatible [DONE] sentinel to complete after a terminal chunk.
	// It is intentionally opt-in: unexpected EOF remains an error by default.
	AllowCleanEOF bool
	// OllamaReasoningEffort opts into Ollama's own real "low"/"medium"/
	// "high"/"max" reasoning_effort values (confirmed against Ollama's
	// official /v1/chat/completions docs) instead of the generic
	// provider's default (no reasoning_effort sent at all). Model ID alone
	// can't distinguish Ollama from other OpenAI-compatible providers
	// sharing this same code path (MiniMax, CustomOpenAI, OpenCode Go all
	// route through buildOpenAIBody too) — this explicit opt-in, set only
	// by internal/providers/ollama.go and ollama_cloud.go, is the correct
	// signal, same pattern as ReasoningSplit/AllowCleanEOF above.
	OllamaReasoningEffort bool
	// VerbatimReasoningEffort sends the thinking level itself as reasoning_effort ("off" as "none") and
	// adds none of the other thinking fields. Used by providers whose API takes reasoning_effort as the
	// ONLY control and lists its own levels per model (Synthetic), so neither the DeepSeek rule (every
	// level but "max" becomes "high", which is DeepSeek's own API) nor the think/thinking fields apply.
	VerbatimReasoningEffort bool
	// SendSafetyIdentifier sends Request.SafetyIdentifier as safety_identifier
	// (when set). Opt-in: only an API that has the field gets it (OpenAI's own);
	// a gateway that does not know it could 400 on an unknown field.
	SendSafetyIdentifier bool
	// ProviderName names the provider in an API error ("synthetic API error 402"). Empty keeps "openai",
	// the name every OpenAI-dialect provider has always shared here.
	ProviderName string
	// ErrorText, when set, extracts the human-readable message from an error body the provider sent in a
	// shape of its own (Synthetic answers {"error":"<text>"}, a plain string). An empty result falls back
	// to the raw body, exactly as before.
	ErrorText func(body []byte) string
}

// openAIWireRequest is the internal wire format sent to the API.
type openAIRequest struct {
	Model           string            `json:"model"`
	Messages        []json.RawMessage `json:"messages"`
	Tools           []openAITool      `json:"tools,omitempty"`
	MaxTokens       int               `json:"max_tokens,omitempty"`
	Stream          bool              `json:"stream"`
	StreamOptions   *streamOpts       `json:"stream_options,omitempty"`
	Think           *bool             `json:"think,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	Thinking        map[string]any    `json:"thinking,omitempty"`
	ReasoningSplit  bool              `json:"reasoning_split,omitempty"`
	SafetyID        string            `json:"safety_identifier,omitempty"`
}

type streamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}
type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}
type openAIFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

func DoOpenAIStream(ctx context.Context, client *http.Client, apiURL, apiKey string,
	req *OpenAIRequest, extraHeaders map[string]string, cb types.StreamCallback) (*types.Response, error) {

	body, err := buildOpenAIBody(req)
	if err != nil {
		return nil, err
	}
	if req.ReasoningSplit {
		body.ReasoningSplit = true
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, v := range extraHeaders {
		httpReq.Header.Set(k, v)
	}

	httpResp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(httpResp.Body)
		name := req.ProviderName
		if name == "" {
			name = "openai"
		}
		if req.ErrorText != nil {
			if text := req.ErrorText(b); text != "" {
				b = []byte(text)
			}
		}
		return nil, types.NewProviderAPIError(name, httpResp.StatusCode, b)
	}
	return parseOpenAIStream(ctx, httpResp.Body, req.AllowCleanEOF, cb)
}

// translateMessageToOpenAI converts a types.Message to OpenAI wire format.
func translateMessageToOpenAI(msg types.Message) []json.RawMessage {
	switch msg.Role {
	case types.RoleUser:
		// Check if it's a tool result message
		var toolResults []map[string]any
		var contentParts []map[string]any
		for _, p := range msg.Parts {
			if p.ToolResult != nil {
				// OpenAI tool result with optional images
				if len(p.ToolResult.Images) == 0 {
					toolResults = append(toolResults, map[string]any{
						"role": "tool", "tool_call_id": p.ToolResult.ID, "content": p.ToolResult.Output,
					})
				} else {
					var parts []map[string]any
					if p.ToolResult.Output != "" {
						parts = append(parts, map[string]any{"type": "text", "text": p.ToolResult.Output})
					}
					for _, img := range p.ToolResult.Images {
						parts = append(parts, map[string]any{
							"type":      "image_url",
							"image_url": map[string]string{"url": "data:" + img.MimeType + ";base64," + img.Base64},
						})
					}
					toolResults = append(toolResults, map[string]any{
						"role": "tool", "tool_call_id": p.ToolResult.ID, "content": parts,
					})
				}
			} else if p.Image != nil {
				contentParts = append(contentParts, map[string]any{
					"type":      "image_url",
					"image_url": map[string]string{"url": "data:" + p.Image.MimeType + ";base64," + p.Image.Base64},
				})
			} else if p.Text != "" {
				contentParts = append(contentParts, map[string]any{"type": "text", "text": p.Text})
			}
		}
		// Tool results become individual tool messages
		if len(toolResults) > 0 {
			var msgs []json.RawMessage
			for _, tr := range toolResults {
				d, _ := json.Marshal(tr)
				msgs = append(msgs, d)
			}
			return msgs
		}
		// User text/image message
		if len(contentParts) == 1 && contentParts[0]["type"] == "text" {
			d, _ := json.Marshal(map[string]string{"role": "user", "content": contentParts[0]["text"].(string)})
			return []json.RawMessage{d}
		}
		d, _ := json.Marshal(map[string]any{"role": "user", "content": contentParts})
		return []json.RawMessage{d}

	case types.RoleAssistant:
		wire := map[string]any{"role": "assistant", "content": ""}
		var tcs []map[string]any
		for _, p := range msg.Parts {
			if p.Text != "" {
				wire["content"] = p.Text
			} else if p.Thinking != nil {
				wire["reasoning_content"] = p.Thinking.Content
			} else if p.ToolCall != nil {
				tcs = append(tcs, map[string]any{
					"id": p.ToolCall.ID, "type": "function",
					"function": map[string]any{"name": p.ToolCall.Name, "arguments": string(p.ToolCall.Input)},
				})
			}
		}
		if len(tcs) > 0 {
			wire["tool_calls"] = tcs
		}
		d, _ := json.Marshal(wire)
		return []json.RawMessage{d}
	}
	return nil
}

func buildOpenAIBody(oaiReq *OpenAIRequest) (*openAIRequest, error) {
	req := oaiReq.Request
	messages := make([]json.RawMessage, 0, len(req.Messages)+1)
	if req.SystemPrompt != "" {
		sysMsg, _ := json.Marshal(map[string]string{"role": "system", "content": req.SystemPrompt})
		messages = append(messages, sysMsg)
	}
	for _, m := range req.Messages {
		messages = append(messages, translateMessageToOpenAI(m)...)
	}

	var tools []openAITool
	for _, t := range req.Tools {
		tools = append(tools, openAITool{
			Type:     "function",
			Function: openAIFunction{Name: t.Name, Description: t.Description, Parameters: t.InputSchema},
		})
	}

	body := &openAIRequest{
		Model: req.Model, Messages: messages, Tools: tools,
		MaxTokens: req.MaxTokens, Stream: true,
		StreamOptions: &streamOpts{IncludeUsage: true},
	}

	if req.ThinkingLevel != "" && oaiReq.VerbatimReasoningEffort {
		body.ReasoningEffort = req.ThinkingLevel
		if req.ThinkingLevel == "off" {
			body.ReasoningEffort = "none"
		}
	} else if req.ThinkingLevel != "" {
		level := req.ThinkingLevel
		isDeepSeek := strings.Contains(req.Model, "deepseek")
		if level == "off" {
			t := false
			body.Think = &t
			if isDeepSeek {
				body.Thinking = map[string]any{"type": "disabled"}
			}
		} else {
			t := true
			body.Think = &t
			body.ReasoningEffort = translateThinkingLevel(req.Model, level, oaiReq.OllamaReasoningEffort)
			if isDeepSeek {
				body.Thinking = map[string]any{"type": "enabled"}
			}
		}
	}
	if oaiReq.SendSafetyIdentifier {
		body.SafetyID = req.SafetyIdentifier
	}
	return body, nil
}

// translateThinkingLevel maps harness's universal thinking level to the
// wire-level reasoning_effort string for OpenAI-compatible providers.
// ollamaReasoningEffort is set only by internal/providers/{ollama,
// ollama_cloud}.go (via OpenAIRequest.OllamaReasoningEffort) — model ID
// alone can't distinguish Ollama from other providers sharing this same
// code path (MiniMax, CustomOpenAI, OpenCode Go).
func translateThinkingLevel(model, level string, ollamaReasoningEffort bool) string {
	if strings.Contains(model, "deepseek") {
		// DeepSeek's own API has exactly 3 real effort values (low, high,
		// max — confirmed against official docs) and collapses any other
		// requested name server-side (e.g. xhigh→high, ultra→max). "max"
		// is one of harness's own universal levels now, so it's passed
		// through unchanged instead of being forced here — DeepSeek
		// already accepts it as one of its 3 native values. xhigh still
		// collapses to "high" (its own documented mapping), matching
		// DeepSeek's behavior rather than second-guessing it. NOTE: "low"
		// and "medium" both still fall through to the pre-existing "high"
		// default below — that's unrelated to this xhigh/max change and
		// left untouched (see Harness's own docs/changelog for the
		// decision not to touch it here).
		if level == "max" {
			return "max"
		}
		return "high"
	}
	if strings.HasPrefix(model, "o1") || strings.HasPrefix(model, "o3") || strings.HasPrefix(model, "o4") {
		switch level {
		case "low":
			return "low"
		case "medium":
			return "medium"
		default:
			// o-series has no xhigh/max of its own — both clamp to "high",
			// same as the pre-existing high/xhigh handling.
			return "high"
		}
	}
	if ollamaReasoningEffort {
		// Ollama's OpenAI-compatible /v1/chat/completions endpoint accepts
		// reasoning_effort directly with "low"/"medium"/"high"/"max"
		// (confirmed against Ollama's own docs) — a real native "max", not
		// a collapsed alias. xhigh has no Ollama equivalent, so it clamps
		// to the highest level Ollama actually has.
		switch level {
		case "low", "medium", "high", "max":
			return level
		case "xhigh":
			return "max"
		}
	}
	return ""
}

// stripThinkingTags removes inline reasoning delimiters that some OpenAI-
// compatible providers leak into their reasoning_content or content streams
// (Qwen, DeepSeek, MiniMax, …) — even with reasoning_split enabled. The
// closing tag most often slips into either the last reasoning_content delta
// or the first content delta at the thinking→answer transition. The opening
// tag is rarer but stripped too for symmetry.
//
// Returns the cleaned string and whether anything was actually stripped.
// When stripped=true and cleaned=="", the entire chunk was a tag and the
// caller should drop the emit (otherwise we'd emit an empty delta).
//
// This is intentionally provider-agnostic: it lives at the parser funnel so
// every consumer (streaming TUI render AND the persisted history message
// built via NewAssistantToolCallMessage at the bottom of parseOpenAIStream)
// sees the same clean text. Anthropic never emits these tags in the first
// place (wire-typed blocks) so its parser is unaffected.
func stripThinkingTags(s string) (cleaned string, stripped bool) {
	if !strings.ContainsAny(s, "<") {
		return s, false
	}
	cleaned = s
	for _, tag := range []string{"</thinking>", "<think>", "<thinking>", "</think>", "<!-- /thinking -->", "<!-- thinking -->"} {
		if strings.Contains(cleaned, tag) {
			cleaned = strings.ReplaceAll(cleaned, tag, "")
			stripped = true
		}
	}
	if stripped {
		cleaned = strings.TrimSpace(cleaned)
	}
	return cleaned, stripped
}

func parseOpenAIStream(ctx context.Context, body io.Reader, allowCleanEOF bool, cb types.StreamCallback) (*types.Response, error) {
	emit := func(e types.StreamEvent) {
		if cb != nil {
			cb(e)
		}
	}

	resp := &types.Response{}
	type toolState struct {
		id      string
		name    string
		argsBuf string
	}
	toolsByIdx := map[int]*toolState{}
	var textBuf, reasoningBuf string

	var sawDone bool
	var sawTerminalChunk bool
	sseCh, sseErr := ParseSSE(ctx, body)
	for sse := range sseCh {
		if sse.Data == "[DONE]" {
			sawDone = true
			break
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(sse.Data), &event); err != nil {
			continue
		}
		if u, ok := event["usage"].(map[string]any); ok {
			resp.Usage.InputTokens, resp.Usage.CacheRead, resp.Usage.CacheWrite = splitPromptTokens(u)
			resp.Usage.OutputTokens = int(jsonFloat(u, "completion_tokens"))
		}
		choices, _ := event["choices"].([]any)
		// MiniMax emits a final finish_reason chunk, then a separate usage
		// chunk, and closes the SSE response without [DONE]. Treat that
		// protocol-specific clean EOF as complete only when explicitly enabled.
		if len(choices) > 0 {
			if choice, ok := choices[0].(map[string]any); ok {
				if reason, _ := choice["finish_reason"].(string); reason != "" {
					sawTerminalChunk = true
				}
			}
		}

		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)

		if r, ok := delta["reasoning_content"].(string); ok && r != "" {
			if r, _ = stripThinkingTags(r); r != "" {
				reasoningBuf += r
				emit(types.StreamEvent{Type: types.StreamThinkingDelta, Delta: r})
			}
		} else if r, ok := delta["reasoning"].(string); ok && r != "" {
			if r, _ = stripThinkingTags(r); r != "" {
				reasoningBuf += r
				emit(types.StreamEvent{Type: types.StreamThinkingDelta, Delta: r})
			}
		}
		if text, ok := delta["content"].(string); ok && text != "" {
			c, stripped := stripThinkingTags(text)
			// Defense in depth: some providers emit the closing tag in the
			// FIRST content delta right at the thinking→answer transition.
			// If the entire chunk was a tag, drop it (no empty emit).
			if !stripped || c != "" {
				if stripped {
					text = c
				}
				textBuf += text
				emit(types.StreamEvent{Type: types.StreamTextDelta, Delta: text})
			}
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, tc := range tcs {
				tcMap, _ := tc.(map[string]any)
				idx := int(jsonFloat(tcMap, "index"))
				if _, exists := toolsByIdx[idx]; !exists {
					ts := &toolState{}
					if fn, ok := tcMap["function"].(map[string]any); ok {
						ts.name, _ = fn["name"].(string)
					}
					// Canonicalize the provider-native tool ID (e.g.
					// "call_xxx") into the harness "toolu_<22chars>" form
					// so the store persists a shape every provider accepts
					// on resume. Deterministic: same native ID always maps
					// to the same canonical ID.
					ts.id = ToolIDFor(tcMap["id"].(string))
					toolsByIdx[idx] = ts
					emit(types.StreamEvent{Type: types.StreamToolStart, ToolID: ts.id, ToolName: ts.name})
				}
				ts := toolsByIdx[idx]
				if fn, ok := tcMap["function"].(map[string]any); ok {
					if args, ok := fn["arguments"].(string); ok {
						ts.argsBuf += args
						emit(types.StreamEvent{Type: types.StreamToolDelta, ToolID: ts.id, ToolName: ts.name, Delta: args})
					}
				}
			}
		}
	}

	resp.Text = textBuf
	for _, ts := range toolsByIdx {
		input := json.RawMessage(ts.argsBuf)
		if len(input) == 0 {
			input = json.RawMessage("{}")
		}
		// Guard against malformed argument JSON from providers (e.g. minimax-m3
		// sometimes streams concatenated JSON fragments). If the accumulated
		// argsBuf is not valid JSON, wrap it in a string so the store can still
		// marshal the Message without failing. agent/tools.Registry.Run detects
		// this wrapper (types.IsRawWrapper) and fails the call with a clean,
		// actionable "malformed tool-call arguments" message before ever
		// reaching the tool's own Execute.
		if !json.Valid(input) {
			if safe, err := json.Marshal(ts.argsBuf); err == nil {
				input = json.RawMessage(`{"` + types.RawWrapperKey + `":` + string(safe) + `}`)
			} else {
				input = json.RawMessage("{}")
			}
		}
		resp.ToolCalls = append(resp.ToolCalls, types.ToolCall{
			ID: ts.id, Name: ts.name, Input: input,
		})
		emit(types.StreamEvent{Type: types.StreamToolEnd, ToolID: ts.id, ToolName: ts.name, ToolArgs: input})
	}

	// On the [DONE] path, the loop above `break`s out WITHOUT draining sseCh
	// to closure — ParseSSE's producer goroutine may still be running (it
	// hasn't necessarily reached its own close(ch)/scanner.Err() yet, since
	// the HTTP server that sent [DONE] may close the connection a moment
	// later). sseErr() is only meaningful once that goroutine has actually
	// finished (see its doc comment), so drain any remaining events before
	// consulting it — normally zero or few, since [DONE] is the stream's own
	// last real event.
	for range sseCh {
	}

	// The channel closing/[DONE] is not by itself proof the response is
	// complete — see ParseSSE's errFn doc comment. A dropped connection
	// mid-stream (e.g. while a tool call's arguments were still being sent)
	// used to fall through here silently: sseCh just stopped yielding events,
	// the loop above exited normally without ever seeing [DONE], and this
	// function returned resp, nil as if the model had genuinely finished —
	// with whatever partial content had arrived by then, no error, no signal
	// to the caller that anything went wrong. Both checks below turn that
	// into a real error, which flows through the SAME path any other stream
	// error already does (runStream returns it to promptSync, which emits
	// EventError) — no changes needed anywhere else in the call chain.
	if err := sseErr(); err != nil {
		return nil, fmt.Errorf("stream connection lost: %w", err)
	}
	if !sawDone && !(allowCleanEOF && sawTerminalChunk) {
		return nil, fmt.Errorf("stream ended unexpectedly before completion (no [DONE] marker received) — the connection likely dropped mid-response")
	}

	emit(types.StreamEvent{
		Type: types.StreamUsage, InputTokens: resp.Usage.InputTokens, OutputTokens: resp.Usage.OutputTokens,
		CacheRead: resp.Usage.CacheRead, CacheWrite: resp.Usage.CacheWrite,
	})
	emit(types.StreamEvent{Type: types.StreamDone})

	resp.Message = types.NewAssistantToolCallMessage(textBuf, reasoningBuf, "", resp.ToolCalls)
	return resp, nil
}

// jsonFloat is an internal helper for parsing float64 from SSE event maps.
// splitPromptTokens turns one OpenAI-dialect usage object into the harness's own accounting: the tokens
// that were FRESH, the tokens read from the provider's prompt cache and the tokens written to it.
//
// The two dialects count differently. Anthropic reports input_tokens as the fresh tokens only, with the
// cache read and the cache write beside it, and the session ADDS them (context = fresh + cache read +
// cache write; cost = fresh*inputPrice + cacheRead*cachePrice + cacheWrite*cacheWritePrice). OpenAI-style
// APIs report prompt_tokens as the WHOLE prompt, and the cache numbers in prompt_tokens_details are
// SUBSETS of it: cached_tokens (read) and, for providers that report it, created_cache_tokens (written).
// Measured on Synthetic: the same 3645-token prompt gave prompt_tokens 3645 on the call that wrote the
// cache (created_cache_tokens 3584, cached_tokens 0) and on the one that read it (cached_tokens 3584,
// created_cache_tokens 0), so neither is extra tokens on top. Handing the numbers over as they arrive
// would count the cached part twice (once in the fresh count, once in its own), so both are taken out of
// the fresh count.
//
// A provider that reports no cache (details absent, null, of another type, or the fields absent, null,
// zero or of another type) gets prompt_tokens unchanged and zeros: nothing changes for it. An inconsistent
// report is clamped so no part is ever negative and the three never add up to more than the prompt (a
// negative number would subtract from the session's running totals and from its cost): the read is taken
// first, and the write gets what is left of the prompt.
func splitPromptTokens(u map[string]any) (fresh, read, written int) {
	prompt := int(jsonFloat(u, "prompt_tokens"))
	if details, ok := u["prompt_tokens_details"].(map[string]any); ok {
		read = int(jsonFloat(details, "cached_tokens"))
		written = int(jsonFloat(details, "created_cache_tokens"))
	}
	read = clampInt(read, 0, prompt)
	written = clampInt(written, 0, prompt-read)
	return prompt - read - written, read, written
}

// clampInt limits v to [lo, hi]. When hi < lo the result is lo.
func clampInt(v, lo, hi int) int {
	if v > hi {
		v = hi
	}
	if v < lo {
		v = lo
	}
	return v
}

func jsonFloat(m map[string]any, key string) float64 {
	v, _ := m[key].(float64)
	return v
}
