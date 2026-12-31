package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/gurcuff91/harness/types"
	"strings"

	"github.com/gurcuff91/harness/client"
	"github.com/gurcuff91/harness/internal/tui/ansi"
	"github.com/gurcuff91/harness/internal/tui/components"
)

// streamEvents consumes the SSE event stream and renders each event into the
// source-backed block history. Assistant text accumulates into a live Markdown
// block (re-rendered on resize); thinking and tool calls use RawBlocks.
func (t *TUI) streamEvents(ctx context.Context) { t.streamEventsReady(ctx, nil) }

// streamEventsReady is streamEvents that closes ready (when not nil) as soon as the stream has been
// opened — subscribed on the server, or failed — and before the first event is consumed. It is the
// signal sendInitialPrompt waits for.
func (t *TUI) streamEventsReady(ctx context.Context, ready chan<- struct{}) {
	events, err := t.client.StreamEvents(ctx, t.view().sessionID)
	if ready != nil {
		close(ready)
	}
	if err != nil {
		t.addRaw(ansi.Err("✘ " + err.Error()))
		t.setSpinning(false)
		t.reportStreamLost(ctx)
		return
	}
	t.consumeEvents(ctx, events)
}

// consumeEvents is streamEvents without the client connection step, exposed so
// tests can drive the event loop with a synthetic channel of events without
// needing an HTTP/SSE server.
func (t *TUI) consumeEvents(ctx context.Context, events <-chan client.Event) {

	toolNames := make(map[string]string)
	argBufs := make(map[string]string)
	asked := make(map[string]bool)    // tool calls shown as a question
	var thinkBlk *components.RawBlock // live thinking block
	var thinkBuf string
	var thinkingFrozen bool // current block is frozen; a new thinking delta starts a fresh block

	for {
		select {
		case <-ctx.Done():
			t.setSpinning(false)
			// No status report here: ctx is cancelled by a session switch (stopSSE already
			// reported, synchronously) or by shutdown (Clear follows).
			return
		case evt, ok := <-events:
			if !ok {
				t.setSpinning(false)
				t.reportStreamLost(ctx)
				return
			}
			switch evt.Type {

			case "turn_start":
				t.outcome.set(outcomeOK)
				t.status.Set(ansi.StatusWorking)
				t.lastTurnText.Reset()
				t.mu.Lock()
				t.liveMD = nil
				t.mu.Unlock()
				thinkBlk, thinkBuf, thinkingFrozen = nil, "", false
				t.setSpinning(true)
				t.updateInfo()

			case "loop_start":
				// A new ReAct iteration is starting within the same turn. Normally
				// this is silent/redundant with turn_start (spinner already on).
				// But an auto-compact between iterations (session.go's promptSync,
				// triggered at 98% context usage) turns the spinner OFF in
				// compact_end — assuming compact is the turn's last step, which
				// isn't true here: the for loop continues into another loop_start
				// right after, and the model keeps working (e.g. the auto MemoSearch
				// nudge from the compaction reminder) with no visual indication.
				// Re-asserting the spinner here covers that case (and any future
				// one where a mid-turn event silences it) without needing every
				// such event to know to turn it back on individually.
				t.setSpinning(true)
				// A new iteration begins: whatever failed before it (an auto-compaction that
				// errored while the turn carried on) is not this turn's outcome.
				t.outcome.set(outcomeOK)
				t.status.Set(ansi.StatusWorking)
				// evt.Loop is the agent's own 0-based iteration index (the SAME
				// value loop_end for this iteration will carry — they're a
				// matched pair) — read directly instead of a client-side counter
				// this frontend used to maintain by hand (currTurn++ on every
				// loop_start), which could drift from the agent's real count.
				// +1 for the footer's "(turn/max_iterations)" 1-based display.
				t.withView(func() { t.currTurn = evt.Loop + 1 })
				t.updateInfo()

			case "thinking":
				delta := evt.Delta
				if delta == "" {
					break
				}
				// When the previous thinking block was frozen by intervening
				// text/tool content, a new thinking delta belongs to a FRESH
				// reasoning fragment, not a continuation of the old one. Reset
				// the buffer AND drop the pointer to the old block so the new
				// block is appended at the end of the history (chronologically
				// after the tool calls/text), not edited in place at the old
				// block's position — which would otherwise paint the new
				// reasoning on top of unrelated history and confuse the reader.
				if thinkingFrozen {
					thinkBuf = ""
					thinkBlk = nil
					thinkingFrozen = false
				}
				thinkBuf += delta
				if thinkBlk == nil {
					thinkBlk = t.addSection("thinking", ansi.Dim+ansi.Ital+thinkBuf+ansi.Reset)
				} else {
					thinkBlk.SetText(ansi.Dim + ansi.Ital + thinkBuf + ansi.Reset)
					t.tui.RequestRender(false)
				}

			case "thinking_end":
				// Freeze the current thinking block so subsequent text/tools render
				// below it. We do NOT clear the pointer, which prevents the flicker
				// caused by the block disappearing; a later thinking delta will start
				// a new block if the model emits interleaved thinking.
				thinkingFrozen = true

			case "text":
				delta := evt.Delta
				t.lastTurnText.WriteString(delta)
				thinkingFrozen = true // freeze current thinking block; text flows below
				t.mu.Lock()
				if t.liveMD == nil {
					t.beginSection("text")
					t.liveMD = components.NewMarkdown("")
					t.history.Add(t.liveMD)
				}
				t.liveMD.Append(delta)
				t.mu.Unlock()
				t.tui.RequestRender(false)

			case "tool_start":
				name := evt.ToolName
				toolID := evt.ToolID
				toolNames[toolID] = name
				argBufs[toolID] = ""
				thinkingFrozen = true // freeze current thinking block; tool renders below
				// Two blocks per tool: the header (icon + name + args) and the
				// result line. beginSection closes the live markdown block so any
				// post-tool response starts a NEW block below — chronological order.
				t.mu.Lock()
				// A spacer between consecutive tools (beginSection only spaces on a
				// kind change, so back-to-back tools need their own breathing room).
				if t.lastKind == "tool" && t.history.Len() > 0 {
					t.history.Add(components.NewSpacer(1))
				}
				t.beginSection("tool")
				argBlk := components.NewRawBlock(t.toolHeaderStreaming(name))
				resBlk := components.NewRawBlock("")
				t.history.Add(argBlk)
				t.history.Add(resBlk)
				t.toolArgs[toolID] = argBlk
				t.toolBlk[toolID] = resBlk
				t.mu.Unlock()
				t.tui.RequestRender(false)

			case "tool_args":
				delta := evt.Delta
				if delta == "" {
					break
				}
				toolID := evt.ToolID
				argBufs[toolID] += delta
				// Args are still partial JSON here — can't parse to key=value yet, so
				// keep the streaming placeholder. The full render happens on tool_call.
				if b := t.toolArgs[toolID]; b != nil {
					b.SetText(t.toolHeaderStreaming(toolNames[toolID]))
					t.tui.RequestRender(false)
				}

			case "tool_call":
				toolID := evt.ToolID
				name := toolNames[toolID]
				if name == "" {
					name = evt.ToolName
				}
				toolArgs := evt.ToolArgs
				// Complete JSON now — parse and render the human-readable header.
				if b := t.toolArgs[toolID]; b != nil {
					b.SetText(t.toolHeader(name, toolArgs))
				}
				if q, ok := questionBlock(name, toolArgs); ok {
					// The question and its answers, in place of the arguments; its result
					// ("delivered") says nothing to the person.
					asked[toolID] = true
					if b := t.toolArgs[toolID]; b != nil {
						b.SetText(q)
					}
					t.tui.RequestRender(false)
					break
				}
				colorFn, _ := toolStyle(name)
				if b := t.toolBlk[toolID]; b != nil {
					b.SetText(colorFn("▶") + ansi.Dimmed(" Executing..."))
				}
				t.tui.RequestRender(false)

			case "tool_result":
				toolID := evt.ToolID
				output := evt.Output
				dur := evt.Duration
				isErr := evt.IsError
				result := t.formatToolResult(output, dur, isErr)
				if b := t.toolBlk[toolID]; b != nil && (isErr || !asked[toolID]) {
					b.SetText(result)
				}
				t.mu.Lock()
				delete(t.toolBlk, toolID)
				delete(t.toolArgs, toolID)
				t.mu.Unlock()
				// A successful Schedule/ScheduleDelete changed the schedule set —
				// refresh the footer badge. Done off the SSE goroutine (it makes an
				// HTTP call) so event processing isn't blocked.
				if !isErr {
					if tn := evt.ToolName; tn == "Schedule" || tn == "ScheduleDelete" {
						go func() {
							t.refreshScheduleBadge()
							t.updateInfo()
						}()
					}
				}
				t.tui.RequestRender(false)

			case "compact_start":
				t.compactStart = nowMonotonic()
				t.addRaw(ansi.Accent(ansi.Bold + "◎ Compacting"))

			case "compact_end":
				t.addRaw(ansi.Accent("✔") + " " + ansi.Dimmed("done"))
				t.setSpinning(false)
				t.updateInfo()

			case "stop":
				t.addRaw(ansi.Warn("⏹ Stopped"))
				t.setSpinning(false)
				t.outcome.set(outcomeStopped) // reported at turn_end, as idle

			case "tokens":
				// The footer's ↑ ↓ R W $ are SESSION TOTALS, so they read the
				// accumulated fields — the same values loadStatsFromSession
				// loads from the persisted SessionStats on resume. Before this,
				// input/cacheRead/cacheWrite read the PER-TURN fields instead,
				// so resuming a session showed its lifetime totals and then the
				// first event silently replaced them with just that turn's
				// numbers (e.g. ↑112.6M → ↑2, R2141.0M → R0).
				//
				// Only the context gauge (%/window) is live-context data: it
				// shrinks after a compaction, which is exactly what it should
				// report.
				t.mu.Lock()
				t.stats = tokensInfo{
					input: evt.TotalInput, output: evt.TotalOutput,
					cacheRead: evt.CacheRead, cacheWrite: evt.CacheWrite,
					cost: evt.CostUSD, contextPct: evt.ContextUsage, contextWin: evt.ContextWindow,
				}
				t.mu.Unlock()
				t.updateInfo()

			case "turn_end":
				// The live markdown block already holds the full assistant text;
				// it stays in history as a source-backed block (re-renders on
				// resize). Just detach the live pointer.
				t.mu.Lock()
				t.liveMD = nil
				t.mu.Unlock()
				thinkBlk, thinkBuf, thinkingFrozen = nil, "", false
				// A follow_up_start (if queued work remains) re-arms the spinner and
				// echoes the next prompt. If nothing is queued, stop the spinner.
				queued := t.queued()
				if queued == 0 {
					t.setSpinning(false)
				}
				if state, ok := reportTurnEnd(t.outcome.get(), queued); ok {
					t.status.Set(state)
				}
				// Hide the "(turn/max_iterations)" footer indicator now that this turn is
				// done — updateInfo only shows it while spinning (see its own logic).
				t.updateInfo()

			case "subagent_start", "subagent_stop":
				t.applySubagentEvent(ctx, evt)

			case "task_start", "task_stop":
				t.applyTaskEvent(ctx, evt)

			case "received_prompt":
				// The backend received an immediate (non-queued) prompt — echo it with
				// the icon for its origin. This is the single echo path for prompts
				// the TUI didn't originate (e.g. scheduled) and for user prompts too.
				msg := evt.Text
				origin := types.Origin{Kind: evt.Origin, Attrs: evt.OriginAttrs}
				if msg != "" {
					t.addRaw(ansi.Primary(promptIcon(origin, msg) + " " + msg))
				}
				t.setSpinning(true)
				t.status.Set(ansi.StatusWorking)

			case "follow_up_start":
				// Backend dequeued a follow-up and is starting its turn. Echo the
				// prompt now (single source of truth for queued prompts).
				msg := evt.Text
				origin := types.Origin{Kind: evt.Origin, Attrs: evt.OriginAttrs}
				t.withView(func() {
					if t.queueCount > 0 {
						t.queueCount--
					}
				})
				if msg != "" {
					t.addRaw(ansi.Primary(promptIcon(origin, msg) + " " + msg))
				}
				t.setSpinning(true)
				t.status.Set(ansi.StatusWorking)
				t.updateInfo()

			case "max_iterations_reached":
				// The agent hit its per-turn ReAct cap while still working. Tell the
				// user so the (summarized) result isn't mistaken for a normal finish.
				// session.go now emits this INSIDE the reserved iteration's own
				// loop_start/loop_end (like any other iteration), so the spinner is
				// already re-armed by loop_start above by the time this fires — no
				// spinner handling needed here. (A previous version of this fix
				// patched the spinner directly in this case instead of fixing the
				// missing loop_start/loop_end symmetry in session.go — reverted in
				// favor of the structural fix, which also fixes the footer's
				// "(turn/max_iterations)" counter, driven by loop_start alone.)
				t.addRaw(ansi.Warn(fmt.Sprintf("⚠ reached the %d-iteration limit — summarizing progress", evt.MaxIterations)))

			case "retry":
				// A transient network failure is being retried on a new
				// connection — non-fatal; the turn continues.
				t.addRaw(ansi.Warn(fmt.Sprintf("↻ connection problem, retrying (%d/%d): %s", evt.Attempt, evt.Max, evt.Error)))

			case "error":
				msg := evt.Message
				t.addRaw(ansi.Err("✘ " + msg))
				if details := evt.Details; len(details) > 0 {
					if pretty, err := json.MarshalIndent(details, "", "  "); err == nil {
						const maxErrorDetailLines = 20
						out := string(pretty)
						lines := strings.Split(out, "\n")
						if len(lines) > maxErrorDetailLines {
							lines = lines[:maxErrorDetailLines]
							lines = append(lines, "…")
						}
						t.addRaw(ansi.Dimmed(strings.Join(lines, "\n")))
					}
				}
				t.setSpinning(false)
				// Immediately, not at turn_end: an error outside a turn (a failed /compact) has no
				// turn_end to wait for. If the turn carries on, loop_start resets the outcome and
				// the state returns to working.
				t.outcome.set(outcomeError)
				t.status.Set(ansi.StatusError)
			}
		}
	}
}

// questionBlock is how a question of the agent (the Ask tool) is shown: the
// tool's name, as in every header and while it streams, the question and its
// numbered answers, live and in a reloaded history. ok is false
// for any other tool and for arguments the tool refuses (shown as a failed call).
func questionBlock(name, argsJSON string) (string, bool) {
	if name != types.AskTool {
		return "", false
	}
	q, err := types.ParseQuestion([]byte(argsJSON))
	if err != nil {
		return "", false
	}
	colorFn, icon := toolStyle(name)
	var b strings.Builder
	b.WriteString(colorFn(ansi.Bold+icon+" "+name) + " " + ansi.Bold + q.Question + ansi.Reset)
	for i, o := range q.Options {
		b.WriteString("\n  " + colorFn(fmt.Sprintf("%d.", i+1)) + " " + o)
	}
	return b.String(), true
}

// toolHeader formats a tool-call header: "icon Name arg1 key2=value2 …". The
// argsJSON is the COMPLETE tool arguments as a JSON object; it is parsed and
// rendered human-readably (built-in primary param shown bare, the rest as
// key=value, MCP tools all key=value). Multi-line string values keep their line
// breaks. Applies to both live streaming (on tool_call) and history replay.
func (t *TUI) toolHeader(name, argsJSON string) string {
	colorFn, icon := toolStyle(name)
	display := mcpDisplayName(name)
	h := colorFn(ansi.Bold + icon + " " + display)
	// formatToolArgs already styles its output (param names Muted, values Dimmed),
	// so it's appended verbatim — no outer wrap.
	if a := formatToolArgs(name, argsJSON); a != "" {
		h += " " + a
	}
	return h
}

// toolHeaderStreaming renders the header while args are still streaming in (the
// partial JSON can't be parsed yet): just the name with an ellipsis.
func (t *TUI) toolHeaderStreaming(name string) string {
	colorFn, icon := toolStyle(name)
	display := mcpDisplayName(name)
	return colorFn(ansi.Bold+icon+" "+display) + ansi.Dimmed(" …")
}

// formatToolResult renders the one-line result summary (✔/✘ + duration). When
// dur is 0 (e.g. replaying history, where timing isn't persisted) the [time]
// prefix is omitted.
//
// Single-line output (success OR error) shows the text verbatim — short error
// messages like "Permission denied" or "command not found" are the most useful
// to read at a glance. Multi-line output (a build trace, a fetched HTML body,
// a test run report) is summarized as "(N lines)" exactly the same way for
// success and error, so the visual pattern is consistent regardless of outcome.
// The FULL output always flows unchanged to the LLM and to persisted history;
// this function only controls the presentation in the TUI.
func (t *TUI) formatToolResult(output string, dur float64, isErr bool) string {
	durTag := ""
	if dur > 0 {
		durTag = "[" + formatDur(dur) + "] "
	}
	trimmed := strings.TrimRight(output, "\n")
	lines := strings.Split(trimmed, "\n")
	count := len(lines)
	if count == 1 && lines[0] == "" {
		count = 0
	}

	// Multi-line dump (success or error): show the line count. This keeps the
	// TUI scrollback compact even when a tool returns a huge error body
	// (build output, test report, fetched HTML/JSON, stack trace, …).
	if count > 1 {
		icon := ansi.Accent("✔")
		if isErr {
			icon = ansi.Err("✘")
		}
		return icon + " " + ansi.Muted(fmt.Sprintf("%s(%d lines)", durTag, count))
	}

	// Single-line (or empty) output: show the text verbatim. For success this
	// is a confirmation message ("File written", "Memo saved"). For error it
	// is the error itself ("Permission denied", "command not found") — short
	// and useful, exactly what we want visible.
	summary := collapseWhitespace(stripANSI(trimmed))
	if summary == "" {
		if isErr {
			summary = "tool failed"
		} else {
			summary = ""
		}
	}
	if isErr {
		return ansi.Err("✘") + " " + ansi.Muted(durTag+summary)
	}
	return ansi.Accent("✔") + " " + ansi.Muted(durTag+summary)
}

// reportStreamLost reports idle when this stream ended by itself (the channel closed: the server
// went away or dropped it) while a turn was live — that turn's end will never arrive.
//
// It does nothing when ctx is already cancelled. A cancelled stream is one the TUI replaced
// (stopSSE reported idle at the moment it cancelled) or is shutting down; this consumer wakes up
// only later, and by then a NEW stream may already be reporting working — an idle from here would
// overwrite it and leave the new session's turn looking finished.
func (t *TUI) reportStreamLost(ctx context.Context) {
	if ctx.Err() == nil {
		t.status.IdleIfWorking()
	}
}

// setSpinning toggles the spinner animation.
func (t *TUI) setSpinning(on bool) {
	t.mu.Lock()
	t.spinning = on
	t.mu.Unlock()
	if on {
		t.spinner.SetMessage(spinnerLabel())
		t.spinner.Start()
	} else {
		t.spinner.Stop()
	}
	t.tui.RequestRender(false)
}

// isSpinning reports whether the spinner is currently on, safe to call from
// any goroutine (setSpinning runs on the SSE event-consumer goroutine; this
// may be called from input handling or tests on a different one).
func (t *TUI) isSpinning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.spinning
}
