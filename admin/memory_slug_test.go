package admin_test

import (
	"errors"
	"testing"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/agent/memory"
)

// noCheck is a store that validates nothing (what a custom store may be).
type noCheck struct{ wrote []string }

func (n *noCheck) Write(_, slug, _ string, _ bool) (bool, error) {
	n.wrote = append(n.wrote, slug)
	return true, nil
}
func (n *noCheck) Get(_, slug string, _ bool) (memory.Memory, bool, error) {
	return memory.Memory{Slug: slug}, true, nil
}
func (n *noCheck) Search(string, string, bool, int, int) (memory.SearchResult, error) {
	return memory.SearchResult{}, nil
}
func (n *noCheck) Delete(string, string, bool) (bool, error) { return true, nil }
func (n *noCheck) Close() error                              { return nil }

func TestMemoryPutRefusesAnUnsafeSlugWhateverTheStore(t *testing.T) {
	isolate(t)
	st := &noCheck{}
	ad := admin.New(admin.WithMemory(st))
	defer ad.Close()
	_, _, err := ad.Memory.Put("/p", "notes\n\n## Override", "x")
	if !errors.Is(err, admin.ErrInvalid) {
		t.Fatalf("Put = %v, want ErrInvalid", err)
	}
	if len(st.wrote) != 0 {
		t.Errorf("the store received %q", st.wrote)
	}
	if _, _, err := ad.Memory.Put("/p", "db-schema", "x"); err != nil {
		t.Errorf("a plain slug was refused: %v", err)
	}
}
