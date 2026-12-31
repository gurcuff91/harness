package tui

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/internal/config"
	"github.com/gurcuff91/harness/internal/providers"
	"github.com/gurcuff91/harness/internal/tui/components"
	"github.com/gurcuff91/harness/types"
)

// slowProvider registers a provider that lists its models once answer is called.
func slowProvider(t *testing.T) (name string, answer func()) {
	t.Helper()
	histSeq++
	name = fmt.Sprintf("tuislow-%d", histSeq)
	release := make(chan struct{})
	var once sync.Once
	answer = func() { once.Do(func() { close(release) }) }
	if err := admin.RegisterOpenAI(name, "http://127.0.0.1:1", admin.ProviderWithFetchModels(func() ([]types.ModelMeta, error) {
		<-release
		return []types.ModelMeta{{ID: "m", ContextWindow: 100000, MaxTokens: 4096}}, nil
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { answer(); admin.UnregisterProvider(name) })
	return name, answer
}

// syncBuffer is a writer the notice's timer and the test share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func startTimed(t *testing.T, tu *TUI) (time.Duration, error) {
	t.Helper()
	tu.editor = components.NewEditor(tu.tui, "ph")
	tu.palette = newPaletteController(tu)
	start := time.Now()
	err := tu.autoConnect(context.Background())
	el := time.Since(start)
	t.Cleanup(func() {
		if c := tu.takeSSECancel(); c != nil {
			c()
		}
	})
	return el, err
}

// The bug: any provider that was down held the start for 30 s.
func TestAProviderThatIsDownDoesNotHoldTheStart(t *testing.T) {
	f := newFallbackFixture(t)
	t.Cleanup(providers.SetListWaitForTest(2 * time.Second))
	down, answer := slowProvider(t)
	tu := f.tui("")
	el, err := startTimed(t, tu)
	if err != nil || tu.model != f.second+"/m" {
		t.Fatalf("model %q, %v", tu.model, err)
	}
	if el > time.Second {
		t.Errorf("the start took %v with a provider it does not use down", el)
	}
	if strings.Contains(screenText(tu), "⚠") {
		t.Errorf("nothing to warn about:\n%s", screenText(tu))
	}

	// /model lists what there is, and the one that is down with the reason; it
	// cannot be chosen, and its models are there once it answers.
	last := func() components.SelectItem { items := tu.modelItems(); return items[len(items)-1] }
	if it := last(); it.Value != down || !it.Disabled || it.Description != "loading" {
		t.Errorf("last item = %+v", it)
	}
	waitFor(t, "the listing to give up on it", func() bool { return last().Description == "not responding" })
	answer()
	waitFor(t, "its models", func() bool { return last().Value == down+"/m" && !last().Disabled })
}

func TestAnUnavailableProviderCannotBeChosen(t *testing.T) {
	f := newFallbackFixture(t)
	slowProvider(t)
	tu := f.tui("")
	if _, err := startTimed(t, tu); err != nil {
		t.Fatal(err)
	}
	tu.palette.openRoot()
	tu.palette.pushSub("model", tu.modelItems())
	items := tu.modelItems()
	tu.palette.enterSub(items[len(items)-1])
	if tu.model != f.second+"/m" || !tu.palette.IsOpen() || strings.Contains(screenText(tu), "⚠") {
		t.Errorf("model %q, open %v:\n%s", tu.model, tu.palette.IsOpen(), screenText(tu))
	}
}

// The default model's own provider is down: another model, and the reason.
func TestWhenTheDefaultProviderIsDownAnotherIsUsedAndSaid(t *testing.T) {
	f := newFallbackFixture(t)
	t.Cleanup(providers.SetListWaitForTest(200 * time.Millisecond))
	down, _ := slowProvider(t)
	config.GetSettingsManager().SetActiveModel(down + "/m")
	tu := f.tui("")
	el, err := startTimed(t, tu)
	if err != nil || tu.model != f.first+"/m" || el > 2*time.Second {
		t.Fatalf("model %q, %v, in %v", tu.model, err, el)
	}
	if want := down + " is not responding. Using " + f.first + "/m."; !strings.Contains(screenText(tu), want) {
		t.Errorf("missing %q:\n%s", want, screenText(tu))
	}
	if got := config.GetSettingsManager().ActiveModel(); got != down+"/m" {
		t.Errorf("the saved default changed to %q", got)
	}
}

func TestWhenTheDefaultProviderFailsItsErrorIsSaid(t *testing.T) {
	f := newFallbackFixture(t)
	if err := admin.RegisterOpenAI("tuiexpired", "http://127.0.0.1:1", admin.ProviderWithFetchModels(func() ([]types.ModelMeta, error) {
		return nil, fmt.Errorf("token expired")
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider("tuiexpired") })
	config.GetSettingsManager().SetActiveModel("tuiexpired/m")
	tu := f.tui("")
	if _, err := startTimed(t, tu); err != nil || !strings.Contains(screenText(tu), "tuiexpired: token expired. Using "+f.first+"/m.") {
		t.Errorf("%v:\n%s", err, screenText(tu))
	}
}

// What was asked for is waited for beyond the listing's limit, and the terminal
// says so meanwhile, leaving nothing behind.
func TestAnExplicitModelOrResumeIsWaitedForWithANotice(t *testing.T) {
	old := waitNoticeAfter
	waitNoticeAfter = 50 * time.Millisecond
	t.Cleanup(func() { waitNoticeAfter = old })
	for _, how := range []string{"--model", "--resume --model"} {
		t.Run(how, func(t *testing.T) {
			f := newFallbackFixture(t)
			t.Cleanup(providers.SetListWaitForTest(50 * time.Millisecond))
			down, answer := slowProvider(t)
			id := ""
			if strings.Contains(how, "resume") {
				id = f.sessionID
			}
			tu, out := f.tui(id), &syncBuffer{}
			tu.startupOut, tu.overrideModel = out, down+"/m"
			go func() {
				for !strings.Contains(out.String(), "Waiting") {
					time.Sleep(5 * time.Millisecond)
				}
				time.Sleep(100 * time.Millisecond)
				answer()
			}()
			if _, err := startTimed(t, tu); err != nil || tu.model != down+"/m" {
				t.Fatalf("model %q, %v", tu.model, err)
			}
			if got := out.String(); got != "Waiting for "+down+"…\r\x1b[K" {
				t.Errorf("terminal got %q", got)
			}
		})
	}
}

// One wait, not one to list and another to create the session, and the cause.
func TestAnExplicitModelWhoseProviderFailsIsAskedOnceAndSaysWhy(t *testing.T) {
	f := newFallbackFixture(t)
	var calls atomic.Int32
	if err := admin.RegisterOpenAI("tuidown", "http://127.0.0.1:1", admin.ProviderWithFetchModels(func() ([]types.ModelMeta, error) {
		calls.Add(1)
		time.Sleep(200 * time.Millisecond)
		return nil, fmt.Errorf("503 no healthy instance")
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider("tuidown") })
	tu := f.tui("")
	tu.overrideModel = "tuidown/m"
	_, err := startTimed(t, tu)
	if err == nil || !strings.Contains(err.Error(), "503 no healthy instance") {
		t.Errorf("err = %v", err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestAQuickStartWritesNothingToTheTerminal(t *testing.T) {
	f := newFallbackFixture(t)
	tu, out := f.tui(""), &syncBuffer{}
	tu.startupOut = out
	if _, err := startTimed(t, tu); err != nil || out.String() != "" {
		t.Errorf("%v, terminal got %q", err, out.String())
	}
}

func TestWithEveryProviderFailingTheReasonIsShown(t *testing.T) {
	f := newFallbackFixture(t)
	f.disconnect(f.first)
	f.disconnect(f.second)
	if err := admin.RegisterOpenAI("tuibroken", "http://127.0.0.1:1", admin.ProviderWithFetchModels(func() ([]types.ModelMeta, error) {
		return nil, fmt.Errorf("token expired")
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider("tuibroken") })
	tu := f.tui("")
	if _, err := startTimed(t, tu); err != nil || !strings.Contains(screenText(tu), "tuibroken (token expired)") {
		t.Errorf("%v:\n%s", err, screenText(tu))
	}
}
