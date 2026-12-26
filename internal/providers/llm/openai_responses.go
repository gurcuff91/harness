package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gurcuff91/harness/types"
)

// The OpenAI Responses dialect (POST /responses, typed response.* SSE events),
// the third dialect next to openai.go (Chat Completions) and anthropic.go
// (Messages). It holds what the PROTOCOL is, with no provider's name in it:
// the request body, the translation of harness's messages into input items,
// the encrypted-reasoning replay, and the stream parser. A provider adds only
// what is its own (URL, credentials, identity headers, how a thinking level
// becomes an effort) through ResponsesRequest and DoResponsesStream. Used by
// codex-oauth (ChatGPT's Codex backend) and meta (Meta Model API).

// ResponsesRequest wraps types.Request with what differs per provider.
type ResponsesRequest struct {
	*types.Request
	// ProviderName names the provider in errors ("meta API error 400").
	ProviderName string
	// PromptCacheKey is sent as prompt_cache_key (empty = omitted).
	PromptCacheKey string
	// SendSafetyIdentifier sends Request.SafetyIdentifier as safety_identifier
	// (when set). Opt-in: Codex's backend does not take it.
	SendSafetyIdentifier bool
	// Reasoning maps the session's thinking level (and model) to the
	// request's reasoning object; nil, or a nil result, sends none.
	Reasoning func(level, model string) *ResponsesReasoning
}

// DoResponsesStream sends one streaming request to url with headers (the
// provider's credentials and identity) and parses the answer. A non-200
// status is a types.ProviderAPIError named after the provider.
func DoResponsesStream(ctx context.Context, client *http.Client, url string, headers map[string]string, r *ResponsesRequest, cb types.StreamCallback) (*types.Response, error) {
	body, err := ResponsesBody(r)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	httpResp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(httpResp.Body)
		return nil, types.NewProviderAPIError(r.ProviderName, httpResp.StatusCode, b)
	}
	return parseResponsesStream(ctx, httpResp.Body, r.ProviderName, cb)
}

// ResponsesBody is the JSON body DoResponsesStream sends (exported for tests
// and for a provider that needs to inspect it).
func ResponsesBody(r *ResponsesRequest) ([]byte, error) {
	out, err := buildResponsesBody(r)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	return data, nil
}

// ParseResponsesStream parses a Responses SSE body (exported for tests).
func ParseResponsesStream(ctx context.Context, body io.Reader, providerName string, cb types.StreamCallback) (*types.Response, error) {
	return parseResponsesStream(ctx, body, providerName, cb)
}

// ── Request translation ──────────────────────────────────────────────────

// responsesToolStreamState tracks one in-flight function_call announced by
// output_item.added — its backend item id (the key), the canonical harness
// tool id (so Start/Delta/End all carry the SAME id and the TUI's block
// pairing works), the function name, and the accumulated argument deltas.
type responsesToolStreamState struct {
	callID  string
	name    string
	argsBuf strings.Builder
}

// canonicalID maps the backend's call_id into the harness-canonical
// "toolu_<24chars>" form — the same multi-provider standard every parser
// feeds the store (parseOpenAIStream hashes "call_xxx" IDs through the same
// ToolIDFor; Anthropic's native toolu_ IDs pass through unchanged), so
// a session's persisted tool IDs stay resume-compatible across providers.
// Deterministic: same call_id → same canonical id.
func (s *responsesToolStreamState) canonicalID() string {
	return ToolIDFor(s.callID)
}

// responsesRequest is the Responses wire body. What is fixed here holds for
// every backend that uses this dialect (each point was verified live):
//   - store: false, and the whole conversation is resent every turn; the
//     provider's prompt cache (prompt_cache_key) is what makes that cheap.
//     Codex's backend REJECTS store:true; Meta accepts both.
//   - include reasoning.encrypted_content: the reasoning comes back as an
//     opaque payload replayed on the next request (buildResponsesInput), the
//     only way these models keep their chain of thought across tool turns.
//   - max_output_tokens is OMITTED: Codex's backend rejects it as unsupported.
//     The session's output ceiling is therefore not sent on this dialect.
//   - the system prompt goes to the top-level instructions field.
//   - tools are FLAT (name/parameters at the top level, no "function").
//   - tool_choice "auto" is the only value every backend takes (Meta 400s
//     on any other, measured).
type responsesRequest struct {
	Model             string               `json:"model"`
	Instructions      string               `json:"instructions,omitempty"`
	Input             []responsesInputItem `json:"input"`
	Tools             []responsesTool      `json:"tools,omitempty"`
	ToolChoice        string               `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool                `json:"parallel_tool_calls,omitempty"`
	Stream            bool                 `json:"stream"`
	Store             bool                 `json:"store"`
	Include           []string             `json:"include,omitempty"`
	PromptCacheKey    string               `json:"prompt_cache_key,omitempty"`
	Reasoning         *ResponsesReasoning  `json:"reasoning,omitempty"`
	SafetyIdentifier  string               `json:"safety_identifier,omitempty"`
}

// ResponsesReasoning is the request's reasoning object. A provider builds it
// from the session's thinking level (ResponsesRequest.Reasoning).
type ResponsesReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type responsesTool struct {
	Type        string          `json:"type"` // "function"
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// responsesInputItem is one input item — the Responses API's tagged union
// ({"type": ...}). Only the variants harness's conversation shape produces:
// messages (user text/image, assistant text), function_call /
// function_call_output pairs, and reasoning replay items.
// Encoding via marshalJSON with manual type tagging (Go's encoding/json has
// no tagged enums; a single struct with an explicit Type field set per
// variant keeps the wire shape explicit).
type responsesInputItem struct {
	Type string `json:"type"` // "message" | "function_call" | "function_call_output" | "reasoning"

	// message variant
	Role    string             `json:"role,omitempty"`
	Content []responsesContent `json:"content,omitempty"`

	// function_call variant
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	CallID    string `json:"call_id,omitempty"`

	// function_call_output variant. Responses API accepts either a plain
	// JSON string OR an array of content parts ([]responsesContent, "input_text"/
	// "input_image") — the same shape as a message's own Content field.
	// json.RawMessage lets buildResponsesInput emit either wire shape from the
	// same struct field: a marshaled Go string when the tool result is
	// text-only, a marshaled []responsesContent array when it carries images
	// (see buildResponsesInput's ToolResult case).
	Output json.RawMessage `json:"output,omitempty"`

	// reasoning variant — summary MUST be present ON REASONING ITEMS (an
	// empty [] passes; the field being OMITTED there is rejected: 400
	// missing_required_parameter) but must NOT appear on ANY other item
	// shape (400 unknown_parameter 'input[N].summary' — the fat-struct bug
	// Gus hit: a plain message item serialized "summary":null). Pointer +
	// nil = omitted; reasoning items set &[].
	ID               string            `json:"id,omitempty"`
	EncryptedContent string            `json:"encrypted_content,omitempty"`
	Summary          *[]map[string]any `json:"summary,omitempty"`
}

type responsesContent struct {
	Type string `json:"type"` // "input_text" | "input_image" | "output_text"
	Text string `json:"text,omitempty"`
	// ImageURL for input_image
	ImageURL string `json:"image_url,omitempty"`
}

func buildResponsesBody(r *ResponsesRequest) (*responsesRequest, error) {
	req := r.Request
	// System prompt → top-level instructions (the backend requires this).
	instructions := req.SystemPrompt

	// The provider decides how a thinking level becomes an effort (each
	// backend lists its own levels); nil sends no reasoning object.
	var reasoning *ResponsesReasoning
	if r.Reasoning != nil {
		reasoning = r.Reasoning(req.ThinkingLevel, req.Model)
	}

	input, err := buildResponsesInput(req.Messages)
	if err != nil {
		return nil, err
	}

	out := &responsesRequest{
		Model:        req.Model,
		Instructions: instructions,
		Input:        input,
		Stream:       true,
		Store:        false,
		Include:      []string{"reasoning.encrypted_content"},
		// prompt_cache_key routes requests that share a prefix to the same
		// cache (the conversation's stable id, as Codex CLI sends it).
		PromptCacheKey: r.PromptCacheKey,
		Reasoning:      reasoning,
	}
	if r.SendSafetyIdentifier {
		out.SafetyIdentifier = req.SafetyIdentifier
	}
	if req.SystemPrompt == "" {
		out.Instructions = ""
	}

	if len(req.Tools) > 0 {
		for _, t := range req.Tools {
			out.Tools = append(out.Tools, responsesTool{
				Type:        "function",
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.InputSchema,
			})
		}
		auto := "auto"
		out.ToolChoice = auto
		parallel := true
		out.ParallelToolCalls = &parallel
	}
	return out, nil
}

// marshalResponsesToolOutput builds function_call_output's "output" field.
// Responses API accepts either a plain string or an array of content parts
// ("input_text"/"input_image", same shape as a user message's own content)
// — see OpenRouter's Responses tool-calling reference. Without this, a
// tool's returned images (e.g. Read loading a screenshot) were silently
// dropped: the old code always sent the plain-string Output, discarding
// ToolResult.Images entirely, so a vision-capable model never received the
// image bytes for its own tool_result — reproduced live against
// gpt-5.6-luna via codex-oauth (the model had to fall back to an OCR
// workaround instead of seeing the screenshot).
//
// Text-only results keep the plain-string shape (matches Codex CLI's own
// behavior and avoids any risk of the array shape being rejected where a
// string was always accepted). Only image-bearing results use the array
// shape, mirroring anthropic.go/openai.go's own image handling.
func marshalResponsesToolOutput(tr *types.ToolResult) (json.RawMessage, error) {
	if len(tr.Images) == 0 {
		return json.Marshal(tr.Output)
	}
	var parts []responsesContent
	if tr.Output != "" {
		parts = append(parts, responsesContent{Type: "input_text", Text: tr.Output})
	}
	for _, img := range tr.Images {
		parts = append(parts, responsesContent{
			Type:     "input_image",
			ImageURL: "data:" + img.MimeType + ";base64," + img.Base64,
		})
	}
	return json.Marshal(parts)
}

// buildResponsesInput translates harness's provider-agnostic messages into the
// Responses API's tagged input items. Tool-call pairing is keyed by the
// SAME ids the provider assigned (call_id on function_call, call_id on
// function_call_output) — no re-keying needed, unlike the Anthropic mapping.
func buildResponsesInput(messages []types.Message) ([]responsesInputItem, error) {
	var items []responsesInputItem
	for _, m := range messages {
		for _, p := range m.Parts {
			switch {
			case p.ToolResult != nil:
				output, err := marshalResponsesToolOutput(p.ToolResult)
				if err != nil {
					return nil, err
				}
				items = append(items, responsesInputItem{
					Type:   "function_call_output",
					CallID: p.ToolResult.ID,
					Output: output,
				})
			case p.ToolCall != nil:
				args := string(p.ToolCall.Input)
				items = append(items, responsesInputItem{
					Type:      "function_call",
					Name:      p.ToolCall.Name,
					Arguments: args,
					CallID:    p.ToolCall.ID,
				})
			case p.Thinking != nil:
				// Replay ONLY when we hold the backend's own opaque pair —
				// the encrypted_content (Signature) AND the item id it was
				// issued under (OpenAIItemID). The backend verifies the
				// payload is bound to that exact id: replaying it under a
				// synthetic id 400s "Encrypted content item_id did not match
				// the target item id" (verified live). Other verified shapes:
				//   - empty encrypted_content + summary:[]                → 400
				//     unknown_parameter 'input[N].summary' (Gus's original
				//     error — an empty-content item is a DIFFERENT shape where
				//     summary isn't a field at all)
				//   - absent summary (with encrypted_content present)     → 400
				//     missing_required_parameter
				// So: no real token pair → DROP the reasoning item entirely
				// (the conversation replays without it; the backend re-reasons
				// from context, exactly what any non-encrypted provider does).
				// It's a prompt-cache hint, not a correctness requirement.
				if p.Thinking.Signature != "" && p.Thinking.OpenAIItemID != "" {
					emptySummary := []map[string]any{}
					items = append(items, responsesInputItem{
						Type:             "reasoning",
						ID:               p.Thinking.OpenAIItemID,
						EncryptedContent: p.Thinking.Signature,
						Summary:          &emptySummary, // MUST be present ([]), pointer so other shapes omit it
					})
				}
			case p.Image != nil:
				items = append(items, responsesInputItem{
					Type: "message", Role: "user",
					Content: []responsesContent{{Type: "input_image", ImageURL: "data:" + p.Image.MimeType + ";base64," + p.Image.Base64}},
				})
			case p.Text != "":
				role := "user"
				if m.Role == types.RoleAssistant {
					role = "assistant"
					items = append(items, responsesInputItem{
						Type: "message", Role: role,
						Content: []responsesContent{{Type: "output_text", Text: p.Text}},
					})
					continue
				}
				items = append(items, responsesInputItem{
					Type: "message", Role: role,
					Content: []responsesContent{{Type: "input_text", Text: p.Text}},
				})
			}
		}
	}
	return items, nil
}

// ── SSE parsing ──────────────────────────────────────────────────────────

// parseResponsesStream parses the OpenAI Responses SSE dialect (response.* typed events). Deliberately
// NOT parseOpenAIStream — api.openai.com's chunk shape (choices[].delta) is
// entirely different from this event stream (response.* typed events).
// Same dropped-connection hardening contract as v0.76.53: the channel
// closing without response.completed is an error, not success.
func parseResponsesStream(ctx context.Context, body io.Reader, providerName string, cb types.StreamCallback) (*types.Response, error) {
	emit := func(e types.StreamEvent) {
		if cb != nil {
			cb(e)
		}
	}

	resp := &types.Response{}
	var textBuf, reasoningBuf string
	var lastReasoningID, lastReasoningEncContent string
	// Accumulate tool calls for resp.ToolCalls — the ReAct loop executes
	// tools from the RETURNED response, not from the event stream (events
	// are the frontends' rendering feed; see parseOpenAIStream doing the
	// same). Missing this made a function_call turn persist an empty
	// assistant message and execute nothing — "the model said nothing".
	var pendingTools []types.ToolCall

	sseCh, sseErr := ParseSSE(ctx, body)
	sawCompleted := false

	// Tool-call streaming state — the Codex dialect announces a function_call
	// via output_item.added (id/call_id/name, empty arguments), streams its
	// arguments via response.function_call_arguments.delta, and finalizes it
	// via output_item.done. All three map onto harness's own three-phase
	// tool event flow (StreamToolStart → StreamToolDelta → StreamToolEnd):
	// without ToolStart/ToolDelta the frontends never render the tool
	// header/streaming args while the call executes (observed live: the TUI
	// showed nothing during the entire Bash/web_search execution).
	toolStates := map[string]*responsesToolStreamState{} // keyed by output_item id

	for sse := range sseCh {
		var event struct {
			Type     string          `json:"type"`
			Item     json.RawMessage `json:"item"`
			Delta    string          `json:"delta"`
			Response json.RawMessage `json:"response"`
		}
		if err := json.Unmarshal([]byte(sse.Data), &event); err != nil {
			continue // non-JSON line (comment/keepalive) — skip
		}
		switch event.Type {
		case "response.output_text.delta":
			textBuf += event.Delta
			emit(types.StreamEvent{Type: types.StreamTextDelta, Delta: event.Delta})
		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			reasoningBuf += event.Delta
			emit(types.StreamEvent{Type: types.StreamThinkingDelta, Delta: event.Delta})
		case "response.output_item.added":
			var item struct {
				Type   string `json:"type"`
				ID     string `json:"id"`
				CallID string `json:"call_id"`
				Name   string `json:"name"`
			}
			if err := json.Unmarshal(event.Item, &item); err != nil || item.Type != "function_call" {
				continue
			}
			st := &responsesToolStreamState{
				callID:  item.CallID,
				name:    item.Name,
				argsBuf: strings.Builder{},
			}
			toolStates[item.ID] = st
			emit(types.StreamEvent{Type: types.StreamToolStart, ToolID: st.canonicalID(), ToolName: st.name})
		case "response.function_call_arguments.delta":
			// The delta event carries the item id (not call_id) — the same
			// key output_item.added registered.
			var d struct {
				ItemID string `json:"item_id"`
				Delta  string `json:"delta"`
			}
			if err := json.Unmarshal([]byte(sse.Data), &d); err != nil {
				continue
			}
			st, ok := toolStates[d.ItemID]
			if !ok || d.Delta == "" {
				continue
			}
			st.argsBuf.WriteString(d.Delta)
			emit(types.StreamEvent{Type: types.StreamToolDelta, ToolID: st.canonicalID(), ToolName: st.name, Delta: d.Delta})
		case "response.output_item.done":
			var item struct {
				Type       string `json:"type"`
				ID         string `json:"id"`
				CallID     string `json:"call_id"`
				Name       string `json:"name"`
				Arguments  string `json:"arguments"`
				EncContent string `json:"encrypted_content"`
			}
			if err := json.Unmarshal(event.Item, &item); err != nil {
				continue
			}
			if item.Type == "reasoning" {
				// Capture the encrypted payload AND its item id for the NEXT
				// turn's replay — the backend verifies the payload is
				// cryptographically bound to the id ("Encrypted content
				// item_id did not match the target item id" on mismatch),
				// so both must round-trip exactly as received.
				lastReasoningID = item.ID
				lastReasoningEncContent = item.EncContent
			}
			if item.Type == "function_call" {
				// Finalize the three-phase flow: reuse the state the added
				// event registered (its canonicalID — so Start/Delta/End all
				// carry the SAME tool id and the TUI's block pairing works),
				// but the FINAL arguments come from the done item (the
				// authoritative complete string).
				st, known := toolStates[item.ID]
				var canonicalID, name string
				if known {
					canonicalID = st.canonicalID()
					name = st.name
				} else {
					// Added event never arrived (defensive) — derive from the
					// done item alone.
					name = item.Name
					canonicalID = ToolIDFor(item.CallID)
				}
				input := json.RawMessage(item.Arguments)
				if len(input) == 0 {
					input = json.RawMessage("{}")
				}
				if !json.Valid(input) {
					if safe, err := json.Marshal(item.Arguments); err == nil {
						input = json.RawMessage(`{"` + types.RawWrapperKey + `":` + string(safe) + `}`)
					} else {
						input = json.RawMessage("{}")
					}
				}
				emit(types.StreamEvent{Type: types.StreamToolEnd, ToolID: canonicalID, ToolName: name, ToolArgs: input})
				pendingTools = append(pendingTools, types.ToolCall{
					ID: canonicalID, Name: name, Input: input,
				})
				delete(toolStates, item.ID)
			}
		case "error":
			// A failure mid-stream (e.g. the server shutting down) arrives as a
			// terminal event instead of an HTTP status: code and message at
			// the top level. It is the provider's error, not a dropped stream.
			var e struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal([]byte(sse.Data), &e)
			return nil, fmt.Errorf("%s stream error: %s: %s", providerName, e.Code, e.Message)
		case "response.completed", "response.incomplete", "response.failed":
			// response.incomplete is terminal too (the output budget ran out,
			// measured on Meta): the turn ends with what came.
			sawCompleted = true
			// Usage rides the final response envelope.
			var envelope struct {
				Usage struct {
					InputTokens        int `json:"input_tokens"`
					OutputTokens       int `json:"output_tokens"`
					InputTokensDetails struct {
						CachedTokens     int `json:"cached_tokens"`
						CacheWriteTokens int `json:"cache_write_tokens"`
					} `json:"input_tokens_details"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(event.Response, &envelope); err == nil {
				// input_tokens INCLUDES the cached ones (measured on Codex
				// 3619/3616 and Meta 6024/6004); the session counts fresh +
				// CacheRead + CacheWrite, so the cached ones are taken out.
				// cache_write_tokens (Codex's name for Anthropic's
				// cache_creation_input_tokens) is taken from what is left.
				in := envelope.Usage.InputTokens
				read := clampInt(envelope.Usage.InputTokensDetails.CachedTokens, 0, in)
				written := clampInt(envelope.Usage.InputTokensDetails.CacheWriteTokens, 0, in-read)
				resp.Usage.InputTokens = in - read - written
				resp.Usage.OutputTokens = envelope.Usage.OutputTokens
				resp.Usage.CacheRead = read
				resp.Usage.CacheWrite = written
			}
			if event.Type == "response.failed" {
				return nil, fmt.Errorf("%s response failed: %s", providerName, string(event.Response))
			}
		}
	}

	// Dropped-connection hardening (v0.76.53 contract): the channel closing
	// is not by itself proof of completion — errFn() reports a genuine read
	// error once drained, and !sawCompleted catches a silent server-side
	// truncation. Both turn into a real error through the same path any
	// other stream error already flows through.
	if err := sseErr(); err != nil {
		return nil, fmt.Errorf("stream connection lost: %w", err)
	}
	if !sawCompleted {
		return nil, fmt.Errorf("stream ended unexpectedly before completion (no response.completed marker received) — the connection likely dropped mid-response")
	}

	resp.Text = textBuf
	resp.ToolCalls = pendingTools
	// Build the persisted assistant message here (same shape parseOpenAIStream
	// uses) — thinking content rides the reasoningBuf, and the LAST reasoning
	// item's id + encrypted_content ride ThinkingPart.{OpenAIItemID,Signature}
	// (harness's own replay-token fields): the Codex backend verifies that
	// opaque payload ON the id it was issued for, so both must round-trip
	// exactly as received.
	resp.Message = types.NewAssistantToolCallMessageWithOpenAIReplay(textBuf, reasoningBuf, lastReasoningID, lastReasoningEncContent, resp.ToolCalls)
	// The encrypted reasoning is kept even when no readable summary came with
	// it (Meta's Ember never sends one; Codex none unless asked): the payload
	// and its id are what the next request replays. The shared constructor
	// keeps a thinking part only when it has text, so it is added here.
	if reasoningBuf == "" && lastReasoningEncContent != "" && lastReasoningID != "" {
		resp.Message.Parts = append([]types.ContentPart{{Thinking: &types.ThinkingPart{
			Signature: lastReasoningEncContent, OpenAIItemID: lastReasoningID,
		}}}, resp.Message.Parts...)
	}
	emit(types.StreamEvent{
		Type: types.StreamUsage, InputTokens: resp.Usage.InputTokens, OutputTokens: resp.Usage.OutputTokens, CacheRead: resp.Usage.CacheRead, CacheWrite: resp.Usage.CacheWrite,
	})
	emit(types.StreamEvent{Type: types.StreamDone})
	return resp, nil
}
