package providers

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gurcuff91/harness/types"
)

// slowProvider answers its model list when released.
type slowProvider struct {
	Provider
	calls atomic.Int32

	mu      sync.Mutex
	release chan struct{}
	err     error
	cached  []types.ModelMeta
}

func newSlow(err error) *slowProvider {
	return &slowProvider{release: make(chan struct{}), err: err}
}
func (p *slowProvider) Name() string { return "slow" }
func (p *slowProvider) Models() []types.ModelMeta {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cached
}
func (p *slowProvider) FetchModels() ([]types.ModelMeta, error) {
	p.mu.Lock()
	release := p.release
	p.mu.Unlock()
	p.calls.Add(1)
	<-release
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	p.cached = []types.ModelMeta{{ID: "m"}}
	return p.cached, nil
}

func quick(t *testing.T, what string, fn func()) {
	t.Helper()
	start := time.Now()
	fn()
	if el := time.Since(start); el > 60*time.Millisecond {
		t.Errorf("%s took %v", what, el)
	}
}

var bg = context.Background()

func TestAListingWaitsOnceForAProviderThatIsDown(t *testing.T) {
	t.Cleanup(SetListWaitForTest(150 * time.Millisecond))
	p := newSlow(nil)
	quick(t, "ModelsNow", func() {
		if _, err := ModelsNow(p); !errors.Is(err, errLoading) {
			t.Errorf("err = %v", err)
		}
	})
	start := time.Now()
	if _, err := ModelsSoon(bg, p); !errors.Is(err, ErrNotResponding) {
		t.Fatalf("err = %v", err)
	}
	if el := time.Since(start); el < 100*time.Millisecond || el > time.Second {
		t.Errorf("waited %v, want ~150ms", el)
	}
	quick(t, "the next listing", func() {
		if _, err := ModelsSoon(bg, p); !errors.Is(err, ErrNotResponding) {
			t.Errorf("err = %v", err)
		}
	})
	if _, err := ModelsNow(p); !errors.Is(err, ErrNotResponding) {
		t.Errorf("ModelsNow = %v", err)
	}

	// Asked for by name, it is waited for, over the request in progress.
	got := make(chan []types.ModelMeta, 1)
	go func() { ms, _ := WaitModels(bg, p); got <- ms }()
	close(p.release)
	if ms := <-got; len(ms) != 1 {
		t.Errorf("models = %v", ms)
	}
	if ms, err := ModelsSoon(bg, p); err != nil || len(ms) != 1 {
		t.Errorf("the late answer was lost: %v, %v", ms, err)
	}
	if n := p.calls.Load(); n != 1 {
		t.Errorf("%d requests, want one shared", n)
	}
}

// Its request failed in the end: it is asked again, but nobody waits for it.
func TestAProviderStillDownIsAskedInTheBackground(t *testing.T) {
	t.Cleanup(SetListWaitForTest(100 * time.Millisecond))
	p := newSlow(errors.New("503"))
	ModelsSoon(bg, p)
	close(p.release)
	if _, err := WaitModels(bg, p); err == nil {
		t.Fatal("want its error")
	}
	p.mu.Lock()
	p.release, p.err = make(chan struct{}), nil
	p.mu.Unlock()
	quick(t, "a listing with the provider still down", func() { ModelsSoon(bg, p) })
	close(p.release)
	if ms, err := WaitModels(bg, p); err != nil || len(ms) != 1 || p.calls.Load() != 2 {
		t.Errorf("recovered: %v, %v, %d requests", ms, err, p.calls.Load())
	}
}

func TestAQuickErrorIsReportedAsItIs(t *testing.T) {
	p := newSlow(errors.New("token expired"))
	close(p.release)
	for _, f := range []func() error{
		func() error { _, err := ModelsSoon(bg, p); return err },
		func() error { _, err := ModelsNow(p); return err },
	} {
		if err := f(); err == nil || err.Error() != "token expired" {
			t.Errorf("err = %v", err)
		}
	}
}

func TestWaitingStopsWithTheContext(t *testing.T) {
	p := newSlow(nil)
	defer close(p.release)
	ctx, cancel := context.WithCancel(bg)
	cancel()
	quick(t, "a cancelled wait", func() {
		if _, err := WaitModels(ctx, p); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	})
}
