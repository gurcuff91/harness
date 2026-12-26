package agent

import (
	"context"
	"testing"

	"github.com/gurcuff91/harness/agent/resources"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/configstore"
	"github.com/gurcuff91/harness/internal/config"
	"github.com/gurcuff91/harness/internal/providers"
)

// The safety identifier reaches every request a session makes, resolved at
// request time: the SDK's (AgentOptions.SafetyIdentifier) > the environment
// variable > the stored setting; nothing set sends nothing.
func TestSafetyIdentifierLayers(t *testing.T) {
	t.Cleanup(config.SwapStoresForTest(configstore.NewInMemoryStore(), configstore.NewInMemoryStore()))
	t.Setenv(config.SafetyIdentifierEnv, "")
	withCleanProviderRegistry(t)
	var thinking string
	p := &originRecorder{fakeThinkingProbeProvider: fakeThinkingProbeProvider{name: "safety-rec", lastThinking: &thinking}}
	providers.AddForTest(p)
	last := func(opts AgentOptions) string {
		t.Helper()
		opts.Store, opts.ResourceLoader = store.NewInMemoryStore(), resources.Nil()
		a := New(opts)
		defer a.Close()
		s, err := a.NewSession(t.TempDir(), "safety-rec/fake-model")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := s.PromptAndWait(context.Background(), "hi"); err != nil {
			t.Fatal(err)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.safety[len(p.safety)-1]
	}
	if got := last(AgentOptions{}); got != "" {
		t.Errorf("nothing set sent %q", got)
	}
	_ = config.GetSettingsManager().SetSafetyIdentifier("from-setting")
	if got := last(AgentOptions{}); got != "from-setting" {
		t.Errorf("setting: got %q", got)
	}
	t.Setenv(config.SafetyIdentifierEnv, "from-env")
	if got := last(AgentOptions{}); got != "from-env" {
		t.Errorf("env: got %q", got)
	}
	if got := last(AgentOptions{SafetyIdentifier: "from-sdk"}); got != "from-sdk" {
		t.Errorf("sdk: got %q", got)
	}
}

// A sub-agent and the Fetch summarizer talk to the provider for the same end
// user: they inherit the parent's SDK value.
func TestSubagentsInheritTheSafetyIdentifier(t *testing.T) {
	a := New(AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil(), SafetyIdentifier: "parent-id"})
	defer a.Close()
	sub, err := a.newSubagent("sys", 5, true)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if sub.opts.SafetyIdentifier != "parent-id" {
		t.Errorf("sub-agent safety identifier = %q", sub.opts.SafetyIdentifier)
	}
	if New(AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil(), SafetyIdentifier: "not valid"}).opts.SafetyIdentifier != "" {
		t.Error("an invalid SDK value was kept")
	}
}
