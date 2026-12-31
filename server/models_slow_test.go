package server

import (
	"testing"
	"time"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/agent/resources"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/client"
	"github.com/gurcuff91/harness/internal/providers"
	"github.com/gurcuff91/harness/logx"
	"github.com/gurcuff91/harness/types"
)

// A provider that is down: neither the listings nor a session's commands wait
// for it, all say so, and closing the server does not wait for a request on it.
func TestAProviderThatIsDownHoldsNothing(t *testing.T) {
	c, good, _ := registryServer(t)
	t.Cleanup(providers.SetListWaitForTest(100 * time.Millisecond))
	release := make(chan struct{})
	const down = "reg-down"
	if err := admin.RegisterOpenAI(down, "http://127.0.0.1:1", admin.ProviderWithFetchModels(func() ([]types.ModelMeta, error) {
		<-release
		return nil, nil
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(release); admin.UnregisterProvider(down) })

	start := time.Now()
	ms, err := c.ListModels()
	if err != nil || findModel(ms, "alpha") == nil {
		t.Fatalf("models: %v, %v", ms, err)
	}
	ps, err := c.GetProviders()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Name == down && p.Error != "not responding" {
			t.Errorf("provider = %+v", p)
		}
	}
	sess, err := c.CreateSession(good+"/alpha", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	cmds, err := c.ListCommands(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	var p client.ParamDef
	for _, cmd := range cmds {
		if cmd.Name == "model" {
			p = cmd.Params[0]
		}
	}
	if len(p.Values) == 0 || p.Unavailable[down] != "not responding" {
		t.Errorf("model param = %+v", p)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("took %v", el)
	}
}

// Closing does not wait for a request that is waiting for a provider.
func TestCloseDoesNotWaitForAProviderThatIsDown(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	asked, release := make(chan struct{}), make(chan struct{})
	const down = "reg-down-close"
	if err := admin.RegisterOpenAI(down, "http://127.0.0.1:1", admin.ProviderWithFetchModels(func() ([]types.ModelMeta, error) {
		close(asked)
		<-release
		return nil, nil
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(release); admin.UnregisterProvider(down) })
	a := agent.New(agent.AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.Nil()})
	srv, err := Start(a, "", ServerOptions{Logger: logx.NewNilLogger()})
	if err != nil {
		t.Fatal(err)
	}
	go client.New(srv.Addr()).ListProviderModels(down)
	<-asked
	start := time.Now()
	if err := srv.Close(); err != nil {
		t.Error(err)
	}
	if el := time.Since(start); el > time.Second {
		t.Errorf("Close took %v", el)
	}
}
