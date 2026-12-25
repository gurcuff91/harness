package schedule

import (
	"context"
	"github.com/gurcuff91/harness/types"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gurcuff91/harness/configstore"
	"github.com/gurcuff91/harness/internal/config"
)

// newTestStore returns a Store over its own fresh in-memory settings store,
// isolated from every other test and from the real ~/.harness.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	return openWith(config.NewSettingsManager(configstore.NewInMemoryStore()))
}

// fileBackedPath returns a temp settings file for tests that simulate several
// harness PROCESSES sharing one settings store: each storeAt(path) is an
// independent FileStore (own snapshot, own manager), connected to the others
// only through the file and its cross-process lock — exactly like real
// processes.
func fileBackedPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "settings.json")
}

func storeAt(t *testing.T, path string) *Store {
	t.Helper()
	fs, err := configstore.NewFileStore(path, 0600)
	if err != nil {
		t.Fatal(err)
	}
	return openWith(config.NewSettingsManager(fs))
}

func TestStoreUpsertAndList(t *testing.T) {
	s := newTestStore(t)
	if err := s.Set("standup", "0 9 * * 1-5", "Generate standup", "sess-A", types.Origin{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Set("cleanup", "@daily", "Clean logs", "sess-A", types.Origin{}); err != nil {
		t.Fatal(err)
	}
	list := s.List()
	if len(list) != 2 {
		t.Fatalf("expected 2, got %d", len(list))
	}
	// Sorted by slug: cleanup, standup.
	if list[0].Slug != "cleanup" || list[1].Slug != "standup" {
		t.Errorf("wrong order: %v", list)
	}

	// Edit preserves audit.
	s.RecordRun("standup", "sess-A", time.Now().UnixMilli())
	s.Set("standup", "0 10 * * 1-5", "Updated", "sess-A", types.Origin{}) // edit
	for _, sc := range s.List() {
		if sc.Slug == "standup" {
			if sc.Runs != 1 {
				t.Errorf("edit should preserve runs, got %d", sc.Runs)
			}
			if sc.Cron != "0 10 * * 1-5" || sc.Prompt != "Updated" {
				t.Errorf("edit didn't apply: %+v", sc)
			}
		}
	}
}

func TestStoreInvalidCron(t *testing.T) {
	s := newTestStore(t)
	if err := s.Set("bad", "not a cron", "x", "sess-A", types.Origin{}); err == nil {
		t.Error("invalid cron should error")
	}
	if err := s.Set("bad", "99 99 * * *", "x", "sess-A", types.Origin{}); err == nil {
		t.Error("out-of-range cron should error")
	}
}

func TestStoreDelete(t *testing.T) {
	s := newTestStore(t)
	s.Set("x", "@hourly", "p", "sess-A", types.Origin{})
	ok, _ := s.Delete("x", "sess-A")
	if !ok {
		t.Error("delete should report existed")
	}
	ok, _ = s.Delete("x", "sess-A")
	if ok {
		t.Error("second delete should report not existed")
	}
}

func TestStorePersistence(t *testing.T) {
	path := fileBackedPath(t)
	s1 := storeAt(t, path)
	s1.Set("x", "@daily", "prompt", "sess-A", types.Origin{})
	// Reopen and verify it loaded.
	s2 := storeAt(t, path)
	if len(s2.List()) != 1 {
		t.Error("schedule should persist across reopen")
	}
}

// Two sessions can each own a schedule with the same slug — no collision.
func TestStoreSameSlugDifferentOwners(t *testing.T) {
	s := newTestStore(t)
	if err := s.Set("daily", "@daily", "sess-A standup", "sess-A", types.Origin{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Set("daily", "@daily", "sess-B standup", "sess-B", types.Origin{}); err != nil {
		t.Fatal(err)
	}
	list := s.List()
	if len(list) != 2 {
		t.Fatalf("expected 2 schedules (one per owner), got %d", len(list))
	}
	// Verify each owner's copy is intact.
	for _, sc := range list {
		if sc.Owner == "sess-A" && sc.Prompt != "sess-A standup" {
			t.Errorf("sess-A prompt corrupted: %q", sc.Prompt)
		}
		if sc.Owner == "sess-B" && sc.Prompt != "sess-B standup" {
			t.Errorf("sess-B prompt corrupted: %q", sc.Prompt)
		}
	}
}

func TestEngineStandardCronFires(t *testing.T) {
	s := newTestStore(t)
	s.Set("minutely", "* * * * *", "run", "sess-A", types.Origin{}) // every minute
	var fired []string
	eng := NewEngine(s, func(sc Schedule) { fired = append(fired, sc.Slug) })
	eng.AddSession("sess-A") // must be watched — see TestEngineIgnoresUnwatchedSessions

	// Engine started at 09:00:30, never run. By 09:01:05 the 09:01:00 tick has
	// passed → fires once.
	start := time.Date(2026, 1, 1, 9, 0, 30, 0, time.Local)
	now := time.Date(2026, 1, 1, 9, 1, 5, 0, time.Local)
	eng.evaluate(start, now)
	if len(fired) != 1 {
		t.Fatalf("expected 1 fire, got %d", len(fired))
	}
	s.RecordRun("minutely", "sess-A", now.UnixMilli()) // engine does this on fire

	// Same minute again → anchored on last run (09:01:05), next is 09:02:00, not
	// yet at 09:01:40 → no double fire.
	fired = nil
	eng.evaluate(start, time.Date(2026, 1, 1, 9, 1, 40, 0, time.Local))
	if len(fired) != 0 {
		t.Errorf("should not double-fire within the minute, got %d", len(fired))
	}
}

// The regression: @every is a relative schedule. Anchoring on last run (not a
// moving cursor) is what makes it fire.
func TestEngineEveryFires(t *testing.T) {
	s := newTestStore(t)
	s.Set("tick", "@every 1m", "run", "sess-A", types.Origin{})
	var fired []string
	eng := NewEngine(s, func(sc Schedule) { fired = append(fired, sc.Slug) })
	eng.AddSession("sess-A")

	start := time.Date(2026, 1, 1, 9, 0, 0, 0, time.Local)
	// Before 1m elapsed → not due.
	eng.evaluate(start, time.Date(2026, 1, 1, 9, 0, 30, 0, time.Local))
	if len(fired) != 0 {
		t.Fatalf("@every 1m should not fire at +30s, got %d", len(fired))
	}
	// After 1m → fires.
	eng.evaluate(start, time.Date(2026, 1, 1, 9, 1, 5, 0, time.Local))
	if len(fired) != 1 {
		t.Fatalf("@every 1m should fire after 1m, got %d", len(fired))
	}
}

// The engine passes each schedule's owner to the fire callback, so a frontend
// can route the fired prompt to the right session.
func TestEngineFiresWithOwner(t *testing.T) {
	s := newTestStore(t)
	s.Set("tick", "* * * * *", "run", "session-abc", types.Origin{})
	var gotOwner string
	eng := NewEngine(s, func(sc Schedule) { gotOwner = sc.Owner })
	eng.AddSession("session-abc")
	start := time.Date(2026, 1, 1, 9, 0, 30, 0, time.Local)
	eng.evaluate(start, time.Date(2026, 1, 1, 9, 1, 5, 0, time.Local))
	if gotOwner != "session-abc" {
		t.Errorf("owner should reach the fire callback, got %q", gotOwner)
	}
}

// Owner survives a store round-trip (persisted in the settings store).
func TestStoreOwnerPersists(t *testing.T) {
	path := fileBackedPath(t)
	s1 := storeAt(t, path)
	s1.Set("x", "@daily", "prompt", "owner-42", types.Origin{})
	s2 := storeAt(t, path)
	for _, sc := range s2.List() {
		if sc.Slug == "x" && sc.Owner != "owner-42" {
			t.Errorf("owner not persisted: got %q", sc.Owner)
		}
	}
}

func TestEngineReadsFreshEachEval(t *testing.T) {
	s := newTestStore(t)
	var fired []string
	eng := NewEngine(s, func(sc Schedule) { fired = append(fired, sc.Slug) })
	eng.AddSession("sess-A")

	start := time.Date(2026, 1, 1, 9, 0, 30, 0, time.Local)
	now := time.Date(2026, 1, 1, 9, 1, 5, 0, time.Local)

	// No schedules yet → nothing fires.
	eng.evaluate(start, now)
	if len(fired) != 0 {
		t.Fatalf("no schedules → no fire, got %d", len(fired))
	}

	// Add one WITHOUT restarting the engine → next evaluate picks it up.
	s.Set("added-live", "* * * * *", "run", "sess-A", types.Origin{})
	eng.evaluate(start, now)
	if len(fired) != 1 || fired[0] != "added-live" {
		t.Errorf("a schedule added at runtime should fire, got %v", fired)
	}

	// Delete it → stops firing.
	fired = nil
	s.Delete("added-live", "sess-A")
	eng.evaluate(start, now)
	if len(fired) != 0 {
		t.Errorf("a deleted schedule should stop firing, got %v", fired)
	}
}

func TestEngineStartStop(t *testing.T) {
	s := newTestStore(t)
	eng := NewEngine(s, func(Schedule) {})
	ctx := context.Background()
	eng.Start(ctx)
	eng.Stop() // must not panic / deadlock
}

func TestValidateMinInterval(t *testing.T) {
	// Sub-minute @every → rejected.
	for _, spec := range []string{"@every 30s", "@every 59s", "@every 500ms"} {
		if err := ValidateCron(spec); err == nil {
			t.Errorf("%q should be rejected (sub-minute)", spec)
		}
	}
	// 1 minute and above → OK.
	for _, spec := range []string{"@every 1m", "@every 90s", "@every 1h", "@hourly", "* * * * *", "0 9 * * 1-5"} {
		if err := ValidateCron(spec); err != nil {
			t.Errorf("%q should be valid: %v", spec, err)
		}
	}
}

// The tool adapter isolates schedules by owner: List shows only the owner's,
// and Delete refuses (no-op) a slug owned by another session.
func TestAdapterOwnerIsolation(t *testing.T) {
	s := newTestStore(t)
	s.Set("mine", "@daily", "p", "sess-A", types.Origin{})
	s.Set("theirs", "@daily", "p", "sess-B", types.Origin{})
	a := NewToolAdapter(s)

	// A sees only its own.
	got := a.Entries("sess-A")
	if len(got) != 1 || got[0].Slug != "mine" {
		t.Fatalf("A should see only 'mine', got %v", got)
	}
	// A cannot delete B's schedule — structurally absent under A's owner bucket.
	if ok, _ := a.Delete("theirs", "sess-A"); ok {
		t.Error("A must not delete B's schedule")
	}
	// It still exists under B.
	found := false
	for _, sc := range s.List() {
		if sc.Slug == "theirs" && sc.Owner == "sess-B" {
			found = true
		}
	}
	if !found {
		t.Error("B's schedule should still exist after A's failed delete")
	}
	// A can delete its own.
	if ok, _ := a.Delete("mine", "sess-A"); !ok {
		t.Error("A should delete its own schedule")
	}
}

// A fired schedule is wrapped in <scheduled slug="…">: the slug must be a plain
// identifier, and a refused one stores nothing.
func TestSetRefusesAnUnsafeSlug(t *testing.T) {
	s := newTestStore(t)
	for _, bad := range []string{"x\">\nreal\n</scheduled>", "a b", "a/b", "<x>", "-lead", "ñ", strings.Repeat("a", MaxSlugLen+1)} {
		if err := s.Set(bad, "@daily", "p", "owner", types.Origin{}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if n := len(s.List()); n != 0 {
		t.Errorf("%d schedules stored after refused writes", n)
	}
	for _, ok := range []string{"daily-standup", "v1.2_report", "A"} {
		if err := s.Set(ok, "@daily", "p", "owner", types.Origin{}); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
}
