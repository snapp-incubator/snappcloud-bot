package schedule

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func openTestSlotFile(t *testing.T) *SlotFile {
	t.Helper()
	s, err := OpenSlotFile(filepath.Join(t.TempDir(), "slots.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Switching a weekly schedule to biweekly carries on from the last
// weekly report instead of starting over.
func TestSlotRunnerBiweeklyFromWeekly(t *testing.T) {
	loc := tehran(t)
	sl, err := ParseSlots("biweekly on saturdays at 06:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	store := openTestSlotFile(t)
	if err := store.SetLastSlot(time.Date(2026, 10, 31, 6, 0, 0, 0, loc)); err != nil {
		t.Fatal(err)
	}
	var builds atomic.Int32
	r := NewSlotRunner(store, sl, func(context.Context) error { builds.Add(1); return nil },
		SlotRunnerOptions{CatchUp: 12 * time.Hour}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Date(2026, 11, 7, 6, 30, 0, 0, loc)
	r.now = func() time.Time { return now }
	r.base = context.Background()

	r.check()
	r.wait()
	if builds.Load() != 0 {
		t.Fatal("the in-between Saturday must not fire")
	}
	if next, _ := r.Next(); !next.Equal(time.Date(2026, 11, 14, 6, 0, 0, 0, loc)) {
		t.Errorf("next = %s", next)
	}
	now = time.Date(2026, 11, 14, 6, 0, 30, 0, loc)
	r.check()
	r.wait()
	r.check()
	r.wait()
	if builds.Load() != 1 {
		t.Fatalf("builds = %d, want 1", builds.Load())
	}
	if next, _ := r.Next(); !next.Equal(time.Date(2026, 11, 28, 6, 0, 0, 0, loc)) {
		t.Errorf("next after firing = %s", next)
	}
}

func newTestSlotRunner(t *testing.T, now *time.Time, builds *atomic.Int32) (*SlotRunner, *SlotFile) {
	t.Helper()
	loc := tehran(t)
	sl, err := ParseSlots("every saturday at 00:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	store := openTestSlotFile(t)
	r := NewSlotRunner(store, sl, func(context.Context) error { builds.Add(1); return nil },
		SlotRunnerOptions{CatchUp: 12 * time.Hour}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.now = func() time.Time { return *now }
	r.base = context.Background()
	return r, store
}

func TestSlotRunnerFiresOncePerSlot(t *testing.T) {
	loc := tehran(t)
	var builds atomic.Int32
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, loc) // Friday
	r, _ := newTestSlotRunner(t, &now, &builds)

	// First start: the past slot is marked, not fired.
	r.check()
	r.wait()
	if builds.Load() != 0 {
		t.Fatal("first start must not fire a past slot")
	}

	now = time.Date(2026, 10, 17, 0, 0, 30, 0, loc) // Saturday 00:00:30
	r.check()
	r.wait()
	r.check()
	r.wait()
	if builds.Load() != 1 {
		t.Fatalf("builds = %d, want exactly 1 for the slot", builds.Load())
	}
}

func TestScheduledJobRequiresPersistentSlot(t *testing.T) {
	loc := tehran(t)
	var builds atomic.Int32
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, loc)
	r, store := newTestSlotRunner(t, &now, &builds)
	r.check()
	last := store.LastSlot()
	// Replace the state file with a directory so the next save must fail.
	if err := os.Remove(store.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(store.path, 0o700); err != nil {
		t.Fatal(err)
	}
	now = time.Date(2026, 10, 17, 0, 1, 0, 0, loc)
	r.check()
	r.wait()
	if builds.Load() != 0 || !store.LastSlot().Equal(last) {
		t.Fatal("the job ran or advanced the slot after state persistence failed")
	}
	if err := os.Remove(store.path); err != nil {
		t.Fatal(err)
	}
	r.check()
	r.wait()
	reopened, err := OpenSlotFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 1 || !reopened.LastSlot().After(last) {
		t.Fatal("the job did not retry with a persistent slot")
	}
}

func TestSlotRunnerCatchUp(t *testing.T) {
	loc := tehran(t)
	var builds atomic.Int32
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, loc)
	r, store := newTestSlotRunner(t, &now, &builds)
	var skipped [][2]time.Time
	r.onSkip = func(slot, next time.Time) { skipped = append(skipped, [2]time.Time{slot, next}) }
	r.check() // marks the previous Saturday
	if len(skipped) != 0 {
		t.Fatalf("the first start is not a skip: %v", skipped)
	}

	// Down over midnight, back at 08:00: inside the window, so it fires.
	now = time.Date(2026, 10, 17, 8, 0, 0, 0, loc)
	r.check()
	r.wait()
	if builds.Load() != 1 {
		t.Fatalf("within catch-up: builds = %d", builds.Load())
	}

	// Down past the window next week: skipped and marked.
	now = time.Date(2026, 10, 24, 13, 0, 0, 0, loc)
	r.check()
	r.wait()
	if builds.Load() != 1 {
		t.Errorf("past catch-up must skip, builds = %d", builds.Load())
	}
	if got := store.LastSlot(); !got.Equal(time.Date(2026, 10, 24, 0, 0, 0, 0, loc)) {
		t.Errorf("skipped slot not marked: %s", got)
	}

	// The skip is told once, with when the timer fires next.
	r.check()
	if len(skipped) != 1 {
		t.Fatalf("skips told = %d, want 1", len(skipped))
	}
	if slot, next := skipped[0][0], skipped[0][1]; !slot.Equal(time.Date(2026, 10, 24, 0, 0, 0, 0, loc)) ||
		!next.Equal(time.Date(2026, 10, 31, 0, 0, 0, 0, loc)) {
		t.Errorf("skip told slot %s, next %s", slot, next)
	}
}

func TestSlotRunnerOneJobAtATime(t *testing.T) {
	var builds atomic.Int32
	now := time.Now()
	r, _ := newTestSlotRunner(t, &now, &builds)
	release := make(chan struct{})
	if err := r.Do("approve", func(context.Context) error { <-release; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := r.Do("manual", func(context.Context) error { return nil }); err == nil {
		t.Error("a second job must be refused while one runs")
	}
	close(release)
	r.wait()
	if err := r.Do("manual", func(context.Context) error { return nil }); err != nil {
		t.Errorf("after the first finished: %v", err)
	}
	r.wait()
}
