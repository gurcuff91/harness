package tui

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/gurcuff91/harness/client"
	"github.com/gurcuff91/harness/internal/providers"
)

// startModel is what a fresh session starts on.
type startModel struct {
	model, thinking string
	models          []client.Model // what was listed to decide it
	warnings        []string
}

// chooseModel decides the model of a fresh session: the settings' one, or the
// first available. It waits only for the provider of that model; every other
// one loads behind, so one that is down cannot hold the start. When the
// settings model cannot be used, the listing of all of them (which waits at most
// 5 s for each) gives the replacement, and the person is told.
//
// With --model there is nothing to choose or wait for here: creating the session
// waits for that provider, once, and reports what is wrong with it.
func (t *TUI) chooseModel() (c startModel) {
	settings, err := t.client.GetSettings()
	if err != nil {
		c.warnings = append(c.warnings, "Failed to reach server. Is harness running?")
		return c
	}
	c.thinking = settings.ThinkingLevel
	if t.overrideModel != "" {
		c.model = t.overrideModel
		go t.client.ListModels() //nolint:errcheck — only loads the other providers, for /model
		return c
	}
	wanted := settings.ActiveModel
	name := providerOf(wanted)
	defer t.waitNotice(func() string { return name })()

	type listing struct {
		models []client.Model
		err    error
	}
	list := func(fn func() ([]client.Model, error)) <-chan listing {
		ch := make(chan listing, 1)
		go func() { ms, err := fn(); ch <- listing{ms, err} }()
		return ch
	}
	all := list(t.client.ListModels) // also what loads the other providers
	var own <-chan listing
	if name != "" {
		own = list(func() ([]client.Model, error) { return t.client.ListProviderModels(name) })
	}
	// Its own answer, or the whole listing, whichever is first.
	var l listing
	select {
	case o := <-own: // nil, never ready, when there is no model to look for
		if hasModel(o.models, wanted) {
			c.model, c.models = wanted, o.models
			return c
		}
		l = <-all
	case l = <-all:
	}
	c.models = l.models
	switch {
	case l.err != nil:
		c.warnings = append(c.warnings, "Failed to reach server. Is harness running?")
	case hasModel(l.models, wanted):
		c.model = wanted
	case len(l.models) == 0:
		c.warnings = append(c.warnings, t.noModelsWarning())
	default:
		c.model = l.models[0].Model
		if wanted != "" {
			c.warnings = append(c.warnings, t.replacedWarning(wanted, c.model))
		}
	}
	return c
}

// replacedWarning says why the default model was replaced: from the provider's
// state, never from which answer came first.
func (t *TUI) replacedWarning(wanted, used string) string {
	name := providerOf(wanted)
	if ps, err := t.client.GetProviders(); err == nil {
		for _, p := range ps {
			switch {
			case p.Name != name || !p.Active || p.Error == "":
			case p.Error == providers.ErrNotResponding.Error():
				return fmt.Sprintf("%s is not responding. Using %s.", name, used)
			default:
				return fmt.Sprintf("%s: %s. Using %s.", name, p.Error, used)
			}
		}
	}
	return fmt.Sprintf("Model '%s' not available. Using first active model.", wanted)
}

// noModelsWarning says why no model can be used: nothing connected, or what is
// connected does not work.
func (t *TUI) noModelsWarning() string {
	var down []string
	if ps, err := t.client.GetProviders(); err == nil {
		for _, p := range ps {
			if p.Active && p.Error != "" {
				down = append(down, p.Name+" ("+p.Error+")")
			}
		}
	}
	if len(down) == 0 {
		return "No active providers. Use /connect to add one."
	}
	return "No provider has models right now: " + strings.Join(down, ", ")
}

func hasModel(models []client.Model, model string) bool {
	for _, m := range models {
		if m.Model == model {
			return true
		}
	}
	return false
}

// providerOf is the provider of a "provider/model".
func providerOf(model string) string {
	name, _, _ := strings.Cut(model, "/")
	return name
}

// waitNoticeAfter is how long a start waits in silence. A variable for tests.
var waitNoticeAfter = 2 * time.Second

// waitNotice tells the person what a slow start is waiting for, on one line that
// stop erases: the TUI has not started, and a start that ends well or badly must
// leave nothing of it on the terminal. what is the provider's name ("" if not
// known), asked only if the notice is shown. stop may be called more than once.
func (t *TUI) waitNotice(what func() string) (stop func()) {
	out := t.startupOut
	if out == nil {
		if !term.IsTerminal(int(os.Stderr.Fd())) {
			return func() {}
		}
		out = os.Stderr
	}
	var mu sync.Mutex
	shown, stopped := false, false
	timer := time.AfterFunc(waitNoticeAfter, func() {
		name := what()
		if name == "" {
			name = "the provider"
		}
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			shown = true
			fmt.Fprintf(out, "Waiting for %s…", name)
		}
	})
	return func() {
		timer.Stop()
		mu.Lock()
		defer mu.Unlock()
		if shown && !stopped {
			fmt.Fprint(out, "\r\x1b[K")
		}
		stopped = true
	}
}
