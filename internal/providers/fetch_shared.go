package providers

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/gurcuff91/harness/types"
)

// ErrNotResponding is what a model listing says of a provider that did not
// answer within ListWait. Its request goes on: the models are there once it
// answers.
var ErrNotResponding = errors.New("not responding")

// errLoading: the first request of a provider is still within ListWait.
var errLoading = errors.New("loading")

// listWait is how long a listing of several providers waits for each one.
// A variable for tests (SetListWaitForTest).
var listWait = 5 * time.Second

// modelFetch is a provider's model request in progress.
type modelFetch struct {
	begun  time.Time
	done   chan struct{} // closed once models and err are set
	models []types.ModelMeta
	err    error
}

// fetchMu guards the requests in progress and why each provider without models
// has none: ErrNotResponding or its own error. Cleared by a success.
var (
	fetchMu  sync.Mutex
	fetches  = map[Provider]*modelFetch{}
	problems = map[Provider]error{}
)

// fetchModels joins the provider's model request in progress, or begins one.
func fetchModels(p Provider) *modelFetch {
	fetchMu.Lock()
	defer fetchMu.Unlock()
	if f := fetches[p]; f != nil {
		return f
	}
	f := &modelFetch{begun: time.Now(), done: make(chan struct{})}
	fetches[p] = f
	wait := listWait
	go func() {
		f.models, f.err = p.FetchModels()
		fetchMu.Lock()
		delete(fetches, p)
		switch {
		case f.err == nil:
			delete(problems, p)
		case time.Since(f.begun) >= wait:
			problems[p] = ErrNotResponding // a timeout, or an error nobody waited for
		default:
			problems[p] = f.err
		}
		fetchMu.Unlock()
		close(f.done)
	}()
	return f
}

// WaitModels returns a provider's models, requesting them when it has none, and
// waits for as long as that request does. Concurrent callers share one request.
func WaitModels(ctx context.Context, p Provider) ([]types.ModelMeta, error) {
	if models := p.Models(); len(models) > 0 {
		return models, nil
	}
	f := fetchModels(p)
	select {
	case <-f.done:
		return f.models, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ModelsSoon is WaitModels for a listing of several providers: it waits at most
// listWait from when the request began (ErrNotResponding), so a provider that is
// down cannot hold the others. While it stays down it is asked again in the
// background and nobody waits for it: it costs one wait, not one per listing.
func ModelsSoon(ctx context.Context, p Provider) ([]types.ModelMeta, error) {
	if models := p.Models(); len(models) > 0 {
		return models, nil
	}
	f := fetchModels(p)
	fetchMu.Lock()
	left := listWait - time.Since(f.begun)
	if errors.Is(problems[p], ErrNotResponding) {
		left = 0
	}
	fetchMu.Unlock()
	timer := time.NewTimer(left)
	defer timer.Stop()
	select {
	case <-f.done:
		return f.models, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
	}
	fetchMu.Lock()
	defer fetchMu.Unlock()
	select {
	case <-f.done: // answered meanwhile
		return f.models, f.err
	default:
	}
	if fetches[p] == f {
		problems[p] = ErrNotResponding
	}
	return nil, ErrNotResponding
}

// ModelsNow returns the models a provider has right now, without waiting; when
// it has none it says why ("loading", "not responding", its own error) and has
// them requested in the background.
func ModelsNow(p Provider) ([]types.ModelMeta, error) {
	if models := p.Models(); len(models) > 0 {
		return models, nil
	}
	fetchModels(p)
	fetchMu.Lock()
	defer fetchMu.Unlock()
	if err := problems[p]; err != nil {
		return nil, err
	}
	return nil, errLoading
}
