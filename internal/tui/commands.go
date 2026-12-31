package tui

import (
	"bytes"
	"context"
	"fmt"
	"github.com/gurcuff91/harness/types"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gurcuff91/harness/client"
	"github.com/gurcuff91/harness/internal/browseropen"
	"github.com/gurcuff91/harness/internal/infoview"
	"github.com/gurcuff91/harness/internal/tui/ansi"
	"github.com/gurcuff91/harness/internal/tui/components"
)

// defaultPlaceholder is the editor's idle hint, restored after a value capture.
const defaultPlaceholder = "Type a message or / for commands..."

// handleSubmit processes editor submission: a captured required value, a slash
// command, or a prompt.
func (t *TUI) handleSubmit(text string) {
	// Capturing a required value (e.g. an API key for /connect). The whole line
	// is the value — don't trim or parse it as a command.
	if t.pending != nil {
		t.captureValue(text)
		return
	}

	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	t.editor.Clear()
	t.bashMode.Store(false) // reset on any submit

	if strings.HasPrefix(text, "/") {
		fields := strings.Fields(text)
		cmd := strings.TrimPrefix(fields[0], "/")
		args := fields[1:]
		t.runCommand(cmd, args)
		return
	}

	// "!" prefix — direct bash execution, bypasses the agent entirely.
	if strings.HasPrefix(text, "!") {
		cmd := strings.TrimSpace(text[1:])
		if cmd == "" {
			return // bare "!" with no command — no-op
		}
		t.execBashCommand(cmd)
		return
	}

	t.submitPrompt(text)
}

// cmdFork forks the current session: creates an exact copy with a new ID,
// switches the TUI to the fork in-place, and prints a one-line notice.
// The history stays on screen unchanged — the fork shares the same content.
func (t *TUI) cmdFork() {
	if t.view().sessionID == "" {
		t.showWarn("No active session.")
		return
	}
	parentName := t.view().sessionName

	fork, err := t.client.ForkSession(t.view().sessionID)
	if err != nil {
		t.showWarn("fork: " + err.Error())
		return
	}

	// Stop the SSE stream for the parent session. The fork is already active on
	// the server (ForkSession registered it); we just need to reconnect the
	// stream to the new session ID so events (turn_start, text_delta, etc.)
	// arrive for the fork, not the parent.
	t.stopSSE()
	// Close the parent session on the server (flush to disk). The fork is a
	// separate session — it stays alive independently.
	t.client.CloseSession(t.view().sessionID) //nolint:errcheck

	// Switch TUI state to the fork.
	t.switchView(fork.ID, fork.Model, fork.Thinking, fork.MaxIterations, fork.Channels, fork.Subagents) // a fork listens to nothing and runs no sub-agents
	t.setTasks(fork.Tasks)
	t.setSessionName(fork.Name)
	t.refreshSubscriptionFlag()
	t.loadStatsFromSession(fork)
	t.loadSessionCommands()

	// Print notice into the existing history (do NOT clear scrollback — the
	// fork shares the same history content as the parent at this point).
	t.addRaw(ansi.Accent("⑂ ") + ansi.Dimmed("forked from "+parentName))
	t.updateInfo()

	// Reconnect SSE to the fork so prompts and events flow correctly.
	t.startSSE(t.baseCtx)
}

// bashCmdTimeout caps how long a direct "!" bash command may run.
const bashCmdTimeout = 30 * time.Second

// execBashCommand runs a shell command directly (bypassing the agent) and
// renders it like a tool call: header styled as Err(bold "$ cmd"), output Dimmed.
func (t *TUI) execBashCommand(cmd string) {
	header := ansi.Warn(ansi.Bold + "$ " + cmd)
	t.addRaw(header)

	go func() {
		ctx, cancel := context.WithTimeout(t.baseCtx, bashCmdTimeout)
		defer cancel()

		c := exec.CommandContext(ctx, "sh", "-c", cmd) //nolint:gosec — intentional user-driven shell
		var out bytes.Buffer
		c.Stdout = &out
		c.Stderr = &out
		runErr := c.Run()

		output := strings.TrimRight(out.String(), "\n")

		var result string
		if ctx.Err() == context.DeadlineExceeded {
			result = ansi.Err("✘ timed out after " + bashCmdTimeout.String())
		} else if runErr != nil {
			if output == "" {
				output = runErr.Error()
			}
			result = ansi.Dimmed(output) + "\n" + ansi.Err("✘ exit: "+runErr.Error())
		} else {
			if output == "" {
				result = ansi.Dimmed("(no output)")
			} else {
				result = ansi.Dimmed(output)
			}
		}

		t.addRaw(result + "\n") // trailing \n keeps next history entry separated
	}()
}

// beginValueCapture clears the editor and shows a guiding placeholder so the
// user types a required value (e.g. an API key) into a clean input. The next
// submission is captured by handleSubmit instead of being run as a command.
func (t *TUI) beginValueCapture(cmd string, args []string, placeholder string) {
	t.pending = &pendingValue{cmd: cmd, args: args}
	t.editor.Clear()
	t.editor.SetPlaceholder(placeholder)
	t.tui.RequestRender(false)
}

// captureValue completes a pending command with the typed value, restores the
// default placeholder, and runs the command. Empty input cancels the capture.
func (t *TUI) captureValue(value string) {
	p := t.pending
	t.pending = nil
	t.editor.Clear()
	t.editor.SetPlaceholder(defaultPlaceholder)

	value = strings.TrimSpace(value)
	if value == "" {
		t.showWarn("Cancelled: " + p.cmd)
		t.tui.RequestRender(false)
		return
	}

	// OAuth code capture (phase two of the native flow started in cmdConnect):
	// the value is an authorization code, not a command argument. Exchange it
	// for tokens and connect. Done off the event goroutine — Exchange makes an
	// HTTP call — so the UI stays responsive.
	if p.oauthVerifier != "" {
		provider := p.args[0]
		go t.completeOAuthConnect(provider, p.oauthVerifier, value)
		return
	}

	t.runCommand(p.cmd, append(p.args, value))
}

// completeOAuthConnect finishes the native OAuth flow: exchange the pasted
// code (via the server's stateless /api/oauth/{provider} endpoint, passing
// back the verifier cmdConnect captured from StartOAuth) for credentials,
// then connect the provider. Runs on its own goroutine.
func (t *TUI) completeOAuthConnect(provider, verifierCode, code string) {
	creds, err := t.client.ExchangeOAuth(provider, code, verifierCode)
	if err != nil {
		t.showWarn(fmt.Sprintf("connect %s: %s", provider, err.Error()))
		return
	}
	if _, err := t.client.ConnectProviderWithCreds(provider, creds); err != nil {
		t.showWarn(fmt.Sprintf("connect %s: %s", provider, err.Error()))
		return
	}
	t.loadSessionCommands()
	t.addRaw(ansi.Accent("✔") + " " + ansi.Dimmed("connected "+provider))
}

// submitPrompt sends a prompt to the session, queueing it locally if a turn is
// already in flight.
// scheduleIcon marks a prompt fired by the scheduler (a clock); outsideIcon a
// prompt that came from outside (a colleague, Herdr, a channel, …); userIcon a
// user prompt. The frontend picks the icon from the prompt's origin, carried by the
// received_prompt / follow_up_start events.
const (
	scheduleIcon = "◷"
	outsideIcon  = "⇌" // a prompt from outside: a colleague, Herdr, a channel, …
	userIcon     = "❯"
)

// promptIcon returns the echo icon of a prompt: three, no more — the person
// at this terminal, a schedule, or anything that came from outside. A fired
// schedule is an origin of kind "schedule", or a channel's origin carrying the
// schedule attribute (it fires back into that conversation). History saved
// before 0.144.0 is still read as it was written: the "scheduled" origin of
// sessions before 0.117.0, and the <scheduled slug="…"> wrapper the text
// carried from 0.117.0 to 0.143.x. Display only: the icon grants nothing.
func promptIcon(origin types.Origin, text string) string {
	if isScheduled(origin) || isScheduledPrompt(text) {
		return scheduleIcon
	}
	switch origin.Kind {
	case "", "user":
		return userIcon
	}
	return outsideIcon
}

// isScheduled reports whether a prompt's origin is a fired schedule.
func isScheduled(o types.Origin) bool {
	return o.Kind == "schedule" || o.Kind == "scheduled" || o.Attr(types.AttrSchedule) != ""
}

// scheduleSlugOf is the slug of a fired schedule's origin ("" when unknown).
func scheduleSlugOf(o types.Origin) string {
	if s := o.Attr(types.AttrSchedule); s != "" {
		return s
	}
	if o.Kind == "schedule" {
		return o.Attr(types.AttrSlug)
	}
	return ""
}

// isScheduledPrompt reports whether text carries the wrapper fired schedules
// were stored with before 0.144.0 (old history only).
func isScheduledPrompt(text string) bool {
	return strings.HasPrefix(strings.TrimLeft(text, " \t\r\n"), "<scheduled ")
}

// herdrOrigin is the origin of a prompt Herdr typed into this terminal.
const herdrOrigin = "herdr"

// originOf tells a typed prompt from one Herdr pasted: Herdr wraps another
// agent's message in <hc from=…>…</hc> and its own notes in a bare <hc>.
// Display only — the origin grants nothing (anyone can type "<hc").
func originOf(text string) string {
	t := strings.TrimLeft(text, " \t\r\n")
	if strings.HasPrefix(t, "<hc>") || strings.HasPrefix(t, "<hc ") {
		return herdrOrigin
	}
	return ""
}

// channelsLabel is the status-line mark of the conversations the session
// listens to, one bracketed group per channel type in binding order: full
// ("[slack: #prod, @gus] [telegram: @bot]") and short, with only the count
// ("[slack: 2] [telegram: 1]"); "" when none. Text only, like the rest of
// that line.
func channelsLabel(chs []client.ChannelInfo) (full, short string) {
	groups := infoview.ChannelGroups(chs)
	if len(groups) == 0 {
		return "", ""
	}
	fullParts := make([]string, 0, len(groups))
	shortParts := make([]string, 0, len(groups))
	for _, g := range groups {
		fullParts = append(fullParts, "["+g.Type+": "+strings.Join(g.Names, ", ")+"]")
		shortParts = append(shortParts, fmt.Sprintf("[%s: %d]", g.Type, len(g.Names)))
	}
	return strings.Join(fullParts, " "), strings.Join(shortParts, " ")
}

// subagentsLabel is the status-line mark of the sub-agents the session has
// running: full ("[scorpion-hero, kano-storm]") and short ("[2]"); "" when none.
func subagentsLabel(names []string) (full, short string) {
	if len(names) == 0 {
		return "", ""
	}
	return "[" + strings.Join(names, ", ") + "]", fmt.Sprintf("[%d]", len(names))
}

// statusLineTexts is the text of the line above the session line, in its full
// and short forms: the sub-agents first, then the channels, two spaces apart.
// "" when there is nothing to show (the line then does not exist).
func statusLineTexts(names []string, chs []client.ChannelInfo) (full, short string) {
	return statusLineTextsWithTasks(names, nil, chs)
}

// statusLineTextsWithTasks is statusLineTexts with the background tasks between
// the sub-agents and the channels: `subagents [a]  tasks [build]  channels […]`.
func statusLineTextsWithTasks(names, tasks []string, chs []client.ChannelInfo) (full, short string) {
	var fulls, shorts []string
	if f, s := subagentsLabel(names); f != "" {
		fulls = append(fulls, "subagents "+f)
		shorts = append(shorts, "subagents "+s)
	}
	if f, s := subagentsLabel(tasks); f != "" { // the same "[a, b]" / "[2]" form
		fulls = append(fulls, "tasks "+f)
		shorts = append(shorts, "tasks "+s)
	}
	if f, s := channelsLabel(chs); f != "" {
		fulls = append(fulls, "channels "+f)
		shorts = append(shorts, "channels "+s)
	}
	return strings.Join(fulls, "  "), strings.Join(shorts, "  ")
}

func (t *TUI) submitPrompt(text string) {
	if t.view().sessionID == "" {
		t.showWarn("No active session.")
		return
	}

	// The backend is the single source of truth for echoing. The TUI no longer
	// paints the prompt itself: it sends to the server and waits for the
	// received_prompt (immediate) or follow_up_start (queued) event, then echoes
	// with the icon matching the prompt's origin. This unifies user and scheduled
	// prompts through one path (the ~ms round-trip is imperceptible).
	if t.isSpinning() {
		t.withView(func() { t.queueCount++ })
		t.updateInfo()
	}

	go func() {
		var opts []client.PromptOption
		if o := originOf(text); o != "" {
			opts = append(opts, client.PromptWithOrigin(o))
		}
		if _, err := t.client.SendPrompt(t.view().sessionID, text, opts...); err != nil {
			t.addRaw(ansi.Err("✘ " + err.Error()))
			t.setSpinning(false)
		}
	}()
}

// runCommand executes a palette/slash command. It is the SINGLE funnel for
// every entry path (palette Enter, Tab+Enter, hand-typed) and the one place
// that enforces required-parameter completeness: if a command needs a value
// that wasn't supplied, it switches the editor into value-capture mode instead
// of running incomplete. Optional params (e.g. a skill's prompt) never block.
func (t *TUI) runCommand(cmd string, args []string) {
	// Completeness gate for session commands with a REQUIRED first param.
	// connect/resume/delete have their own handling below; quit takes none.
	if t.needsRequiredValue(cmd, args) {
		def := t.sessionCommand(cmd)
		paramName := "value"
		if def != nil && len(def.Params) > 0 {
			paramName = def.Params[0].Name
		}
		t.beginValueCapture(cmd, nil,
			fmt.Sprintf("Enter %s for /%s and press Enter (Esc to cancel)", paramName, cmd))
		return
	}

	switch cmd {
	case "quit", "exit":
		t.quit() // closes the session (flush to disk) + exits
		return

	case "fork":
		go t.cmdFork()
		return

	case "new":
		go t.newSessionInPlace()
		return

	case "info":
		go t.showInfo()
		return

	case "context":
		go t.showContext()
		return

	case "queue":
		go t.showQueue()
		return

	case "connect":
		if len(args) < 1 {
			t.showWarn("Usage: /connect <provider> [api_key]")
			return
		}
		t.cmdConnect(args)
		return

	case "disconnect":
		if len(args) < 1 {
			t.showWarn("Usage: /disconnect <provider>")
			return
		}
		go func() {
			if _, err := t.client.DisconnectProvider(args[0]); err != nil {
				t.showWarn(err.Error())
				return
			}
			// Refresh so /model drops the now-unavailable provider's models.
			t.loadSessionCommands()
			t.addRaw(ansi.Accent("✔") + " " + ansi.Dimmed("disconnected "+args[0]))
		}()
		return

	case "resume":
		if len(args) < 1 {
			t.showWarn("Usage: /resume <session_id>")
			return
		}
		t.resumeInPlace(args[0])
		return

	case "delete":
		if len(args) < 1 {
			t.showWarn("Usage: /delete <session_id>")
			return
		}
		go func() {
			if err := t.client.DeleteSession(args[0]); err != nil {
				t.showWarn(err.Error())
				return
			}
			t.addRaw(ansi.Accent("✔") + " " + ansi.Dimmed("deleted session"))
		}()
		return
	}

	// Session-scoped command → exec via API.
	t.execSessionCommand(cmd, args)
}

// cmdConnect connects a provider. OAuth/subscription providers connect directly
// (no key). API-key providers need a key: if none was supplied, drop into
// value-capture mode (clean editor + guiding placeholder) so the key can be
// typed. This is the single funnel — it works whether the command arrived from
// the palette (Enter), from Tab autocomplete + Enter, or typed by hand.
func (t *TUI) cmdConnect(args []string) {
	provider := args[0]
	apiKey := ""
	if len(args) > 1 {
		apiKey = strings.Join(args[1:], " ")
	}

	// Subscription/OAuth providers (e.g. claude-oauth) authenticate via the
	// native OAuth PKCE flow, driven entirely through the server's stateless
	// POST /api/oauth/{provider} endpoint: StartOAuth returns the URL to open
	// AND the verifier this TUI must hold onto — the server itself keeps no
	// state between this call and the Exchange that follows in captureValue.
	// Open the browser now, then drop into value capture so the user pastes
	// back the authorization code. Same two-phase split the CLI uses via the
	// same client.Client methods — neither client imports internal/oauthflow
	// directly anymore. Nothing here spawns a subprocess or leaves raw mode;
	// opening a browser and capturing a pasted value is exactly what the
	// API-key path already does. Provider-agnostic — a new OAuth provider
	// needs no change here.
	if t.providerIsSubscription(provider) {
		st, err := t.client.StartOAuthFlow(provider)
		if err != nil {
			t.showWarn(fmt.Sprintf("connect %s: %s", provider, err.Error()))
			return
		}
		authURL, verifierCode := st.AuthURL, st.VerifierCode
		t.openBrowser(authURL)
		if st.Flow == "device_code" {
			// Nothing to paste: the person confirms the code in the browser and
			// the exchange waits for the approval (on its own goroutine).
			t.addRaw(ansi.Dimmed("Opening your browser to sign in…\n"+
				"If it doesn't open, go to this URL:\n"+authURL+"\n") +
				"Confirm this code there: " + ansi.Accent(st.UserCode) + ansi.Dimmed("\nWaiting for the approval…"))
			go t.completeOAuthConnect(provider, verifierCode, "")
			return
		}
		t.addRaw(ansi.Dimmed("Opening your browser to authenticate…\n" +
			"If it doesn't open, paste this URL manually:\n" + authURL))
		t.pending = &pendingValue{cmd: "connect", args: []string{provider}, oauthVerifier: verifierCode}
		t.editor.Clear()
		t.editor.SetPlaceholder("Paste the authorization code from your browser and press Enter (Esc to cancel)")
		t.tui.RequestRender(false)
		return
	}

	// API-key providers: capture the key if not supplied.
	if apiKey == "" {
		t.beginValueCapture("connect", []string{provider},
			"Paste the API key for "+provider+" and press Enter (Esc to cancel)")
		return
	}

	go func() {
		if _, err := t.client.ConnectProvider(provider, apiKey); err != nil {
			t.showWarn(fmt.Sprintf("connect %s: %s", provider, err.Error()))
			return
		}
		// Refresh the command list so /model picks up the newly available models.
		t.loadSessionCommands()
		t.addRaw(ansi.Accent("✔") + " " + ansi.Dimmed("connected "+provider))
	}()
}

// openBrowser opens url (t.openURL in tests, the default browser otherwise).
func (t *TUI) openBrowser(url string) {
	if t.openURL != nil {
		t.openURL(url)
		return
	}
	browseropen.Open(url)
}

// providerIsSubscription reports whether a provider authenticates via OAuth /
// subscription (and so connects without a typed API key).
func (t *TUI) providerIsSubscription(name string) bool {
	providers, err := t.client.GetProviders()
	if err != nil {
		return false
	}
	for _, p := range providers {
		if p.Name == name {
			return p.IsSubscription
		}
	}
	return false
}

// refreshSubscriptionFlag updates t.isSubscription for the current model so the
// footer's "(sub)" tag stays accurate after a /model change.
func (t *TUI) refreshSubscriptionFlag() {
	model := t.view().model
	models, err := t.client.ListProviderModels(providerOf(model)) // only its own provider: no other can hold this
	if err != nil {
		return
	}
	for _, m := range models {
		if m.Model == model {
			t.withView(func() { t.isSubscription = m.IsSubscription })
			return
		}
	}
}

// execSessionCommand maps a session command to its API exec call.
func (t *TUI) execSessionCommand(cmd string, args []string) {
	if t.view().sessionID == "" {
		t.showWarn("No active session.")
		return
	}

	var def *CommandDef
	for i := range t.sessionCmds {
		if t.sessionCmds[i].Name == cmd {
			def = &t.sessionCmds[i]
			break
		}
	}
	if def == nil {
		t.showWarn("Unknown command: " + cmd)
		return
	}

	params := map[string]any{}
	if len(def.Params) > 0 && len(args) > 0 {
		params[def.Params[0].Name] = strings.Join(args, " ")
	}
	// /import <path>: the server reads the path, so the TUI resolves what only
	// it knows — "~" and a path relative to where the person is.
	if cmd == "import" {
		if p, ok := params["path"].(string); ok {
			params["path"] = expandPath(p)
		}
	}

	go func() {
		status, err := t.client.ExecCommand(t.view().sessionID, cmd, params)
		if err != nil {
			t.showWarn(err.Error())
			return
		}
		t.applyCommandResult(cmd, args, status)
	}()
}

// applyCommandResult refreshes local state after a command (e.g. model change)
// and prints a confirmation line so the user sees the command took effect. The
// exec endpoint returns only a {"status": {code, message}} envelope (never the
// changed value), so the new value is taken from the typed arg — which is what
// the user just supplied, and what the server applied.
func (t *TUI) applyCommandResult(cmd string, args []string, status *client.Status) {
	argVal := strings.Join(args, " ")
	confirm := ""
	switch cmd {
	case "import":
		// The message is the NEW session's id: switch to it like /resume (its
		// history is shown); the session the command ran on is untouched.
		if status != nil && status.Message != "" {
			t.resumeInPlace(status.Message)
			t.addRaw(ansi.Accent("⇣ ") + ansi.Dimmed("imported from "+argVal))
		}
		return
	case "model":
		if argVal != "" {
			t.withView(func() { t.model = argVal })
			t.refreshSubscriptionFlag()
			confirm = "model → " + argVal
		}
	case "thinking":
		if argVal != "" {
			t.withView(func() { t.thinking = argVal })
			confirm = "thinking → " + argVal
		}
	case "rename":
		if argVal != "" {
			t.setSessionName(argVal)
			confirm = "renamed → " + argVal
		}
	case "max-iter":
		if argVal != "" {
			if n, err := strconv.Atoi(argVal); err == nil {
				t.withView(func() { t.maxIterations = n })
				confirm = "max iterations → " + argVal
			}
		}
	}
	// Reset: wipe the TUI's visual history and accumulated stats so the screen
	// matches the now-empty session store.
	if cmd == "reset" {
		t.history.Clear()
		t.mu.Lock()
		t.stats = tokensInfo{}
		t.mu.Unlock()
		t.withView(func() { t.currTurn, t.queueCount = 0, 0 })
		t.liveMD = nil
		t.mu.Lock()
		t.toolBlk = make(map[string]*components.RawBlock)
		t.toolArgs = make(map[string]*components.RawBlock)
		t.lastKind = ""
		t.mu.Unlock()
		t.addRaw(ansi.Accent("✔") + " " + ansi.Dimmed("session reset — history cleared"))
		t.updateInfo()
		t.tui.RequestRender(false)
		return
	}
	// Commands that trigger agent streaming show the spinner instead of a
	// static confirmation (the stream itself is the feedback).
	if cmd == "compact" || strings.HasPrefix(cmd, "skill:") {
		t.setSpinning(true)
		t.updateInfo()
		return
	}
	// Fallback: echo the status message, or the command + args, when the
	// command isn't one we specially confirm — so there's always feedback.
	if confirm == "" {
		if status != nil && status.Message != "" {
			confirm = status.Message
		} else {
			confirm = "/" + cmd
			if len(args) > 0 {
				confirm += " " + strings.Join(args, " ")
			}
		}
	}
	t.addRaw(ansi.Accent("✔") + " " + ansi.Dimmed(confirm))
	t.updateInfo()
}

// showInfo fetches the session info snapshot and renders it in the scrollback.
// Matches the same data the TUI footer shows live, but as a readable panel —
// useful when the footer is too compressed to read, or to capture a snapshot.
func (t *TUI) showInfo() {
	if t.view().sessionID == "" {
		t.showWarn("No active session.")
		return
	}
	info, err := t.client.GetSessionInfo(t.view().sessionID)
	if err != nil {
		t.showWarn("info: " + err.Error())
		return
	}

	sess := info.Session
	stats := sess.Stats

	var b strings.Builder

	// label helpers — 2-space indent aligns labels with the "S" of "◉ Session info".
	// Labels padded to 10 chars so values align in one column.
	dim := func(label, value string) string {
		return "  " + ansi.Dimmed(fmt.Sprintf("%-10s", label)) + value + "\n"
	}
	mut := func(label, value string) string {
		return "  " + ansi.Muted(fmt.Sprintf("%-10s", label)) + value + "\n"
	}

	// Header + blank line
	b.WriteString(ansi.Accent(ansi.Bold+"◉ Session info") + "\n\n")

	// Identity — same 10-char label padding as the rest of the panel
	b.WriteString(dim("harness", info.Version))
	name := sess.Name
	if name == "" {
		name = sess.ID[:8]
	}
	b.WriteString(dim("session", name))
	b.WriteString(dim("id", sess.ID))

	// Model + runtime config
	b.WriteString("\n")
	b.WriteString(mut("model", sess.Model))
	thinking := sess.Thinking
	if thinking == "" {
		thinking = "off"
	}
	b.WriteString(mut("thinking", thinking))
	b.WriteString(mut("iters", fmt.Sprintf("max %d", sess.MaxIterations)))
	if stats.ContextWindow > 0 {
		b.WriteString(mut("context",
			fmt.Sprintf("%.1f%% of %s tokens", stats.ContextUsage*100, compactNum(stats.ContextWindow))))
	}

	// Token / cache / cost
	b.WriteString("\n")
	b.WriteString(mut("tokens",
		fmt.Sprintf("↑%s ↓%s", compactNum(stats.InputTokens), compactNum(stats.OutputTokens))))
	if stats.CacheRead > 0 || stats.CacheWrite > 0 {
		b.WriteString(mut("cache",
			fmt.Sprintf("R%s W%s", compactNum(stats.CacheRead), compactNum(stats.CacheWrite))))
	}
	b.WriteString(mut("cost", fmt.Sprintf("$%.4f", stats.CostUSD)))

	// Quota of the session's provider (cached 60 s by the server). Omitted for
	// a provider without one; a failure is one dimmed line.
	if prov := infoview.ProviderOf(sess.Model); prov != "" {
		q, qerr := t.client.ProviderQuota(prov, false)
		if sec := quotaSection(prov, q, qerr, time.Now()); sec != "" {
			b.WriteString("\n" + sec)
		}
	}

	// Environment
	b.WriteString("\n")
	if info.OS != "" {
		b.WriteString(mut("system", info.OS+"/"+info.Arch))
	}
	if info.Terminal != "" {
		b.WriteString(mut("terminal", info.Terminal))
	}
	b.WriteString(mut("mcps", fmt.Sprintf("%d connected", info.MCPConnected)))
	b.WriteString(mut("schedules", fmt.Sprintf("%d", info.ScheduleCount)))
	if len(sess.Subagents) > 0 {
		b.WriteString(mut("subagents", strings.Join(sess.Subagents, ", ")))
	}
	if len(sess.Tasks) > 0 {
		b.WriteString(mut("tasks", taskNamesLine(sess.Tasks)))
	}
	for _, g := range infoview.ChannelGroups(sess.Channels) {
		b.WriteString(mut(g.Type, strings.Join(g.Names, ", ")))
	}

	// Runtime state
	if info.Busy {
		queued := ""
		if info.QueueDepth > 0 {
			queued = fmt.Sprintf(" (%d queued)", info.QueueDepth)
		}
		b.WriteString("\n  " + ansi.Warn("⚙ busy"+queued) + "\n")
	}

	// Trailing blank line so the next message in the scrollback has breathing room.
	t.addRaw(strings.TrimRight(b.String(), "\n") + "\n")
}

// showContext fetches the context breakdown and renders it in the scrollback
// as an 8×8 grid where each cell represents 1/64th of the model's context
// window. Components fill cells using ceiling division (any fraction of a cell
// counts as a full cell), so even a tiny component always shows at least 1 cell.
// Order: system prompt → tools → conversation → free.
func (t *TUI) showContext() {
	if t.view().sessionID == "" {
		t.showWarn("No active session.")
		return
	}
	bd, err := t.client.GetSessionContext(t.view().sessionID)
	if err != nil {
		t.showWarn("context: " + err.Error())
		return
	}

	win := bd.ContextWindow
	if win == 0 {
		t.showWarn("context: context window size unknown (no model metadata yet).")
		return
	}

	const gridCells = 64                 // 8×8
	cellSize := float64(win) / gridCells // tokens per cell (15625 for 1M window)

	// Each component gets ceil(tokens/cellSize) cells — minimum 1 if tokens > 0.
	// S and T are static (their token counts don't change turn-to-turn), so
	// their cell counts are always fixed. C grows as the conversation grows.
	// free = 64 - sC - tC - cC (may differ from 64-round(actual/win*64),
	// but the actual bar below is always the honest representation of window%).
	cellsFor := func(n int) int {
		if n <= 0 {
			return 0
		}
		c := int(math.Round(float64(n) / cellSize))
		if c < 1 {
			c = 1
		}
		if c > gridCells {
			c = gridCells
		}
		return c
	}

	sC := cellsFor(bd.System)
	tC := cellsFor(bd.Tools)
	cC := cellsFor(bd.Conversation)
	fC := gridCells - sC - tC - cC
	if fC < 0 {
		fC = 0
	}

	// Build the 64-char sequence: S T C ░
	seq := strings.Repeat("S", sC) +
		strings.Repeat("T", tC) +
		strings.Repeat("C", cC) +
		strings.Repeat("░", fC)
	// Pad to exactly 64 in case of rounding edge cases.
	for len(seq) < gridCells {
		seq += "░"
	}
	seq = seq[:gridCells]

	// Build all grid lines first (17 lines: header + 8×(cell+sep) - last sep + footer).
	var gridLines []string
	gridLines = append(gridLines, ansi.Dimmed("  ┌─┬─┬─┬─┬─┬─┬─┬─┐"))
	for row := 0; row < 8; row++ {
		// Cell row.
		var cellLine strings.Builder
		cellLine.WriteString(ansi.Dimmed("  │"))
		for col := 0; col < 8; col++ {
			ch := string(seq[row*8+col])
			switch ch {
			case "S":
				cellLine.WriteString(ansi.Primary("S"))
			case "T":
				cellLine.WriteString(ansi.Warn("T"))
			case "C":
				cellLine.WriteString(ansi.Accent("C"))
			default:
				cellLine.WriteString(ansi.Dimmed("░"))
			}
			if col < 7 {
				cellLine.WriteString(ansi.Dimmed("│"))
			}
		}
		cellLine.WriteString(ansi.Dimmed("│"))
		gridLines = append(gridLines, cellLine.String())
		// Separator (not after last row).
		if row < 7 {
			gridLines = append(gridLines, ansi.Dimmed("  ├─┼─┼─┼─┼─┼─┼─┼─┤"))
		}
	}
	gridLines = append(gridLines, ansi.Dimmed("  └─┴─┴─┴─┴─┴─┴─┴─┘"))

	// Legend lines — dense (no gaps between items), one blank before cell note.
	// Labels padded to 6 chars, values right-aligned to 6 chars → columns align.
	cellK := float64(win) / gridCells / 1000
	legendLines := []string{
		ansi.Primary("S") + ansi.Muted(fmt.Sprintf(" %-6s  %6s", "system", compactNum(bd.System))),
		ansi.Warn("T") + ansi.Muted(fmt.Sprintf(" %-6s  %6s", "tools", compactNum(bd.Tools))),
		ansi.Accent("C") + ansi.Muted(fmt.Sprintf(" %-6s  %6s", "conv", compactNum(bd.Conversation))),
		ansi.Dimmed(fmt.Sprintf("░ %-6s  %6s", "free", compactNum(bd.FreeSpace))),
		"",
		ansi.Dimmed(fmt.Sprintf("cell ≈ %.1fk tokens", cellK)),
	}

	// Zip grid lines + legend lines — legend items appear on consecutive lines
	// (including separator lines) so no visual gaps between them.
	var b strings.Builder
	b.WriteString(ansi.Accent(ansi.Bold+"◉ Context breakdown") + "\n\n")

	for i, gl := range gridLines {
		b.WriteString(gl)
		if i < len(legendLines) {
			b.WriteString("   " + legendLines[i])
		}
		b.WriteByte('\n')
	}

	// Separator + actual bar — same 2-space indent as the grid.
	b.WriteString("\n  " + ansi.Dimmed(strings.Repeat("─", 52)) + "\n")

	if bd.LastRealTotal > 0 && win > 0 {
		usedPct := float64(bd.LastRealTotal) / float64(win) * 100
		uf := int(usedPct / 100 * 36)
		if uf < 1 {
			uf = 1
		}
		bigBar := ansi.Primary(strings.Repeat("█", uf)) + ansi.Dimmed(strings.Repeat("░", 36-uf))
		b.WriteString("  " + ansi.Muted("actual") + fmt.Sprintf("  [%s]  ", bigBar) +
			ansi.Primary(fmt.Sprintf("%.1f%%", usedPct)) + " used\n")
		b.WriteString(fmt.Sprintf("          %s used · %s free · %s total\n",
			ansi.Primary(compactNum(bd.LastRealTotal)),
			ansi.Dimmed(compactNum(bd.FreeSpace)),
			ansi.Dimmed(compactNum(win))))
	} else {
		b.WriteString("  " + ansi.Muted("estimated") + "  ~" +
			ansi.Primary(compactNum(bd.EstimatedTotal)) + " tokens\n")
		b.WriteString(ansi.Dimmed("  (no turn yet — actual count unavailable)\n"))
	}

	t.addRaw(strings.TrimRight(b.String(), "\n") + "\n")
}

// expandPath resolves a path the person typed: "~" (their home) and a path
// relative to the TUI's working directory, made absolute for the server.
func expandPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	if !filepath.IsAbs(p) {
		if cwd, err := os.Getwd(); err == nil {
			p = filepath.Join(cwd, p)
		}
	}
	return filepath.Clean(p)
}

// taskNamesLine is the /info row of the background tasks: their names.
func taskNamesLine(tasks []client.Task) string {
	names := make([]string, 0, len(tasks))
	for _, t := range tasks {
		names = append(names, t.Name)
	}
	return strings.Join(names, ", ")
}
