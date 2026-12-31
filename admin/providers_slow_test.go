package admin_test

import (
	"context"
	"testing"
	"time"

	"github.com/gurcuff91/harness/internal/providers"
	"github.com/gurcuff91/harness/types"
)

// slow is a fake that does not answer its model list until released.
type slow struct {
	*fake
	release chan struct{}
}

func newSlow(name string, ids ...string) *slow {
	return &slow{newFake(name, ids...), make(chan struct{})}
}
func (p *slow) Models() []types.ModelMeta {
	select {
	case <-p.release:
		return p.fake.Models()
	default:
		return nil
	}
}
func (p *slow) FetchModels() ([]types.ModelMeta, error) { <-p.release; return p.fake.Models(), nil }

func TestAProviderThatIsDownDoesNotHoldTheListing(t *testing.T) {
	ad := newAdmin(t)
	t.Cleanup(providers.SetListWaitForTest(100 * time.Millisecond))
	good, down := newFake("good", "a"), newSlow("down", "x")
	useProviders(t, down, good)
	start := time.Now()
	list, err := ad.Providers.Models(context.Background(), "")
	if err != nil || len(list) != 1 || list[0].Model != "good/a" {
		t.Fatalf("models = %+v, %v", list, err)
	}
	infos, _ := ad.Providers.List(context.Background())
	if infos[0].Error != "not responding" || infos[1].Error != "" || infos[1].ModelCount != 1 {
		t.Errorf("providers = %+v", infos)
	}
	if el := time.Since(start); el > time.Second {
		t.Errorf("took %v", el)
	}
	close(down.release)
	if list, err = ad.Providers.Models(context.Background(), "down"); err != nil || len(list) != 1 {
		t.Errorf("by name it is waited for: %+v, %v", list, err)
	}
}

// With nothing else to offer, an empty list would be worse than the wait.
func TestWithNoOtherProviderTheListingWaitsForTheSlowOne(t *testing.T) {
	ad := newAdmin(t)
	t.Cleanup(providers.SetListWaitForTest(30 * time.Millisecond))
	first, second := newSlow("first", "x"), newSlow("second", "y")
	defer close(second.release)
	useProviders(t, second, first)
	time.AfterFunc(120*time.Millisecond, func() { close(first.release) })
	list, err := ad.Providers.Models(context.Background(), "")
	if err != nil || len(list) != 1 || list[0].Model != "first/x" {
		t.Fatalf("models = %+v, %v", list, err)
	}
}
