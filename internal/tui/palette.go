package tui

import (
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gurcuff91/harness/internal/tui/components"
)

// paletteController is the command palette: a multi-level, filterable command
// menu that opens when the editor begins with "/". Level 1 shows root commands;
// selecting a command that needs a value pushes a level-2 sub-palette with
// dynamic options (providers, sessions, fixed values). Port of v1's palette
// stack onto v3's SelectList component.
//
// Key behaviors (mirroring v1):
//   - Enter on a leaf command → execute; on a list command → push sub-palette;
//     on a free/value command → prefill the editor.
//   - Tab → autocomplete into the editor without executing.
//   - Esc / Backspace-to-empty → pop one level, or close at the root.
//
// Concurrency: the render timer's goroutine calls Render (it reads open) while the input goroutine
// — and, for a clipboard image paste, a helper goroutine, through the editor's OnChange — drive the
// rest. So `open` is atomic, and `levels` is only ever touched through the small accessors below,
// which hold mu for the one read or write and nothing else: no callback and no call into the list
// or the editor ever runs under it. The list and the editor guard their own state (see SelectList
// and Editor).
type paletteController struct {
	tui  *TUI
	list *components.SelectList
	open atomic.Bool

	// mu guards levels.
	mu sync.Mutex
	// levels is the navigation stack. levels[0] is the root; pushing a
	// sub-palette appends. Each level remembers the command that opened it.
	levels []paletteLevel
}

// paletteLevel is one frame of the palette stack.
type paletteLevel struct {
	items     []components.SelectItem
	parentCmd string // command that opened this level ("" for root)
}

func newPaletteController(t *TUI) *paletteController {
	p := &paletteController{tui: t}
	p.list = components.NewSelectList(nil, 8)
	p.list.OnSelect = p.onEnter
	p.list.OnCancel = p.onCancel
	return p
}

// IsOpen reports whether the palette is currently showing.
func (p *paletteController) IsOpen() bool { return p.open.Load() }

// depth returns the number of stacked levels.
func (p *paletteController) depth() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.levels)
}

// Render shows the list when open, nothing otherwise.
func (p *paletteController) Render(width int) []string {
	if !p.open.Load() {
		return nil
	}
	return p.list.Render(width)
}

// HandleInputConsumed forwards navigation/Tab/select/cancel keys to the palette
// while open. Printable characters fall through to the editor so the user keeps
// typing the filter. Returns true to consume the input.
func (p *paletteController) HandleInputConsumed(data string) bool {
	if !p.open.Load() {
		return false
	}
	switch data {
	case "\t": // Tab → autocomplete into the editor without executing.
		p.onTab()
		return true
	case "\x1b[A", "\x1b[B", "\x1bOA", "\x1bOB", "\r", "\n", "\x1b":
		p.list.HandleInput(data)
		p.tui.tui.RequestRender(false)
		return true
	case "\x7f", "\x08": // Backspace.
		// In a sub-palette with an empty filter, Backspace pops back to the
		// parent level instead of deleting (mirrors v1). Otherwise it falls
		// through to the editor so the filter shrinks normally.
		if p.depth() > 1 && p.tui.editor.Value() == "" {
			p.popLevel()
			p.list.SetFilter("")
			p.tui.tui.RequestRender(false)
			return true
		}
		return false
	}
	return false
}

// onEditorChange opens/filters/closes the palette based on editor content.
func (p *paletteController) onEditorChange(text string) {
	// While capturing a required value (e.g. an API key), the editor content is
	// the value — never interpret a leading "/" as a command palette trigger.
	if p.tui.pending != nil {
		return
	}
	// Root level: open + filter while typing "/word" (no space yet).
	if strings.HasPrefix(text, "/") && !strings.Contains(text, " ") {
		if !p.open.Load() {
			p.openRoot()
		}
		if p.depth() == 1 {
			p.list.SetFilter(strings.TrimPrefix(text, "/"))
		}
		p.tui.tui.RequestRender(false)
		return
	}
	// Sub-level: the editor was cleared on push, so any typed text here is the
	// sub-palette filter (e.g. narrowing a provider/session list).
	if p.open.Load() && p.depth() > 1 {
		p.list.SetFilter(text)
		p.tui.tui.RequestRender(false)
		return
	}
	// Root level with a space / non-slash text → close so the user can type
	// free-form arguments.
	if p.open.Load() && p.depth() == 1 {
		p.close()
	}
}

func (p *paletteController) openRoot() {
	items := p.tui.rootCommandItems()
	p.mu.Lock()
	p.levels = []paletteLevel{{items: items}}
	p.mu.Unlock()
	p.list.SetItems(items)
	p.open.Store(true) // after the list holds the items, so a render never shows a stale list
	p.tui.tui.RequestRender(false)
}

func (p *paletteController) close() {
	if !p.open.Swap(false) {
		return
	}
	p.mu.Lock()
	p.levels = nil
	p.mu.Unlock()
	p.tui.tui.RequestRender(false)
}

// pushSub opens a level-2 palette for parentCmd with the given items.
func (p *paletteController) pushSub(parentCmd string, items []components.SelectItem) {
	p.mu.Lock()
	p.levels = append(p.levels, paletteLevel{items: items, parentCmd: parentCmd})
	p.mu.Unlock()
	p.list.SetItems(items)
	p.tui.editor.Clear()
	p.tui.tui.RequestRender(false)
}

// popLevel removes the top level; returns false if already at the root.
func (p *paletteController) popLevel() bool {
	p.mu.Lock()
	if len(p.levels) <= 1 {
		p.mu.Unlock()
		return false
	}
	p.levels = p.levels[:len(p.levels)-1]
	items := p.levels[len(p.levels)-1].items
	p.mu.Unlock()
	p.list.SetItems(items)
	return true
}

// curParent returns the parentCmd of the current (top) level.
func (p *paletteController) curParent() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.levels) == 0 {
		return ""
	}
	return p.levels[len(p.levels)-1].parentCmd
}

// onCancel handles Esc / Ctrl+C from the list: pop one level, or close at root.
func (p *paletteController) onCancel() {
	if p.popLevel() {
		p.tui.editor.SetValue("/")
		p.tui.tui.RequestRender(false)
		return
	}
	p.tui.editor.Clear()
	p.close()
}

// onEnter handles confirming the highlighted item.
func (p *paletteController) onEnter(item components.SelectItem) {
	if p.depth() == 1 {
		p.enterRoot(item)
		return
	}
	p.enterSub(item)
}

// enterRoot processes Enter on a root-level command.
func (p *paletteController) enterRoot(item components.SelectItem) {
	cmd := item.Value
	switch p.tui.cmdType(cmd) {
	case "quit":
		p.tui.editor.Clear()
		p.close()
		p.tui.quit()
	case "list", "list-free":
		subs := p.tui.getSubItems(cmd)
		p.pushSub(cmd, subs)
	default: // "none", "optional", "free"
		// Delegate to runCommand — the single funnel. For "free" (required value)
		// it switches to value-capture; for none/optional it runs immediately.
		p.tui.editor.Clear()
		p.close()
		p.tui.runCommand(cmd, nil)
	}
}

// enterSub processes Enter on a level-2 item.
func (p *paletteController) enterSub(item components.SelectItem) {
	if item.Disabled {
		return
	}
	parent := p.curParent()
	token := item.Value
	if item.ID != "" {
		token = item.ID
	}
	// Delegate to runCommand — it is the single funnel that decides whether the
	// command runs now or needs to capture a required value (e.g. an API key for
	// a non-subscription /connect). This keeps Enter-on-list and Tab+Enter
	// behaving identically.
	p.close()
	p.tui.editor.Clear()
	p.tui.runCommand(parent, []string{token})
}

// onTab autocompletes the highlighted item into the editor without executing.
func (p *paletteController) onTab() {
	sel, ok := p.list.Selected()
	if !ok {
		return
	}
	if p.depth() == 1 {
		cmd := sel.Value
		switch p.tui.cmdType(cmd) {
		case "list", "list-free":
			subs := p.tui.getSubItems(cmd)
			p.pushSub(cmd, subs)
		case "free":
			p.tui.editor.SetValue("/" + cmd + " ")
			p.close()
		default: // none, optional, quit
			p.tui.editor.SetValue("/" + cmd)
			p.close()
		}
		p.tui.tui.RequestRender(false)
		return
	}
	if sel.Disabled {
		return
	}
	// Level 2 → prefill "/parent token" in the editor.
	token := sel.Value
	if sel.ID != "" {
		token = sel.ID
	}
	p.tui.editor.SetValue("/" + p.curParent() + " " + token)
	p.close()
	p.tui.tui.RequestRender(false)
}

// ── Command classification + dynamic sub-items (ported from v1) ──────────────

// cmdType classifies a command for palette flow:
//
//	quit      → exit
//	none      → execute immediately, no args
//	optional  → execute immediately, arg optional
//	free      → prefill editor, user types a value
//	list      → push sub-palette of fixed/dynamic values
//	list-free → push sub-palette, then (for connect) maybe type an API key
func (t *TUI) cmdType(cmd string) string {
	switch cmd {
	case "quit", "exit":
		return "quit"
	case "connect":
		return "list-free"
	case "disconnect", "resume", "delete":
		return "list"
	case "info", "context", "queue":
		return "none"
	}
	for _, c := range t.sessionCmds {
		if c.Name != cmd {
			continue
		}
		if len(c.Params) == 0 {
			return "none"
		}
		p := c.Params[0]
		if !p.Required {
			return "optional"
		}
		if len(p.Values) > 0 {
			return "list"
		}
		return "free"
	}
	return "none"
}

// sessionCommand returns the CommandDef for a session-scoped command, or nil.
func (t *TUI) sessionCommand(cmd string) *CommandDef {
	for i := range t.sessionCmds {
		if t.sessionCmds[i].Name == cmd {
			return &t.sessionCmds[i]
		}
	}
	return nil
}

// needsRequiredValue reports whether a session command has a REQUIRED first
// param with a free-form value (not a fixed list) that the caller didn't
// supply. Such commands must capture the value before running. Commands whose
// required param is a fixed list are satisfied via the level-2 sub-palette, and
// optional params (e.g. a skill's prompt) never block execution.
func (t *TUI) needsRequiredValue(cmd string, args []string) bool {
	if len(args) > 0 {
		return false // value already provided
	}
	def := t.sessionCommand(cmd)
	if def == nil || len(def.Params) == 0 {
		return false
	}
	p := def.Params[0]
	return p.Required && len(p.Values) == 0
}

// getSubItems returns the level-2 options for a command.
func (t *TUI) getSubItems(cmd string) []components.SelectItem {
	switch cmd {
	case "connect":
		return t.providersByActive(false)
	case "disconnect":
		return t.providersByActive(true)
	case "resume", "delete":
		return t.sessionsForCWD(true)
	case "model":
		return t.modelItems()
	}
	for _, c := range t.sessionCmds {
		if c.Name != cmd {
			continue
		}
		for _, p := range c.Params {
			if len(p.Values) > 0 {
				var items []components.SelectItem
				for _, v := range p.Values {
					items = append(items, components.SelectItem{Value: v, Label: v})
				}
				return items
			}
		}
	}
	return nil
}

// modelItems are the models that can be used right now, and after them the
// providers that have none, with the reason. Asked when the list opens: a slow
// provider's models may have arrived since the session began.
func (t *TUI) modelItems() []components.SelectItem {
	cmds, err := t.client.ListCommands(t.view().sessionID)
	if err != nil {
		cmds = t.sessionCmds
	}
	var items []components.SelectItem
	for _, c := range cmds {
		if c.Name != "model" || len(c.Params) == 0 {
			continue
		}
		p := c.Params[0]
		for _, v := range p.Values {
			items = append(items, components.SelectItem{Value: v, Label: v})
		}
		down := make([]string, 0, len(p.Unavailable))
		for name := range p.Unavailable {
			down = append(down, name)
		}
		sort.Strings(down)
		for _, name := range down {
			items = append(items, components.SelectItem{Value: name, Label: name, Description: p.Unavailable[name], Disabled: true})
		}
	}
	return items
}

// providersByActive lists providers filtered by active state. When active is
// true it returns connected providers (for disconnect) and tags subscriptions;
// when false it returns inactive providers (for connect).
func (t *TUI) providersByActive(active bool) []components.SelectItem {
	providers, err := t.client.GetProviders()
	if err != nil {
		return nil
	}
	var items []components.SelectItem
	for _, p := range providers {
		if p.Active != active {
			continue
		}
		// Prefer the human-friendly display name for the label; fall back to the
		// slug. The dynamic description ("API key · 12 models", ...) comes straight
		// from the core, uniform across providers. Value stays the slug — that's
		// what /connect needs. Flag marks subscriptions so connect can branch
		// (OAuth = execute directly; API key = prompt for a key) without parsing
		// the human-readable description.
		label := p.DisplayName
		if label == "" {
			label = p.Name
		}
		items = append(items, components.SelectItem{Value: p.Name, Label: label, Description: p.Description, Flag: p.IsSubscription})
	}
	return items
}

// sessionsForCWD lists sessions in the current directory (optionally excluding
// the active one) for resume/delete sub-palettes.
func (t *TUI) sessionsForCWD(excludeActive bool) []components.SelectItem {
	cwd, _ := os.Getwd()
	sessions, err := t.client.ListSessions(cwd)
	if err != nil {
		return nil
	}
	var items []components.SelectItem
	for _, s := range sessions {
		id := s.ID
		if excludeActive && id == t.view().sessionID {
			continue
		}
		name := s.Name
		if name == "" && len(id) >= 8 {
			name = id[:8]
		}
		// Description: "<relative time> · <short model> · <cwd>" — the most
		// distinguishing signals when picking a session to resume.
		var segs []string
		if rel := relativeTime(s.LastActiveAt); rel != "" {
			segs = append(segs, rel)
		}
		if sm := shortModel(s.Model); sm != "" {
			segs = append(segs, sm)
		}
		segs = append(segs, shortenPath(s.CWD))
		items = append(items, components.SelectItem{
			Value:       name,
			Label:       name,
			Description: strings.Join(segs, " · "),
			ID:          id,
		})
	}
	return items
}
