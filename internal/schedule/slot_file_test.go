package schedule

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSlotFileLoadsExistingReportState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unused-pvcs.json")
	oldJSON := []byte(`{"reports":null,"lastSlot":"2026-10-31T06:00:00+03:30","firstSeen":{}}`)
	if err := os.WriteFile(path, oldJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenSlotFile(path)
	if err != nil {
		t.Fatal(err)
	}
	loc := tehran(t)
	previous := time.Date(2026, 10, 31, 6, 0, 0, 0, loc)
	if !store.LastSlot().Equal(previous) {
		t.Fatalf("loaded slot = %s, want %s", store.LastSlot(), previous)
	}

	slots, err := ParseSlots("biweekly on saturdays at 06:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	next := slots.Next(previous, store.LastSlot())
	if want := previous.AddDate(0, 0, 14); !next.Equal(want) {
		t.Fatalf("next slot after upgrade = %s, want %s", next, want)
	}
	if err := store.SetLastSlot(next); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSlotFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reopened.LastSlot().Equal(next) {
		t.Fatalf("saved slot = %s, want %s", reopened.LastSlot(), next)
	}
}
