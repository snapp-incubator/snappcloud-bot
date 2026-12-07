package schedule

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// SlotFile persists the last slot for one runner.
type SlotFile struct {
	path string
	mu   sync.Mutex
	last time.Time
}

type slotState struct {
	LastSlot time.Time `json:"lastSlot"`
}

// OpenSlotFile loads the saved slot. A missing file means the runner has
// no previous slot. Older report state files use the same lastSlot field.
func OpenSlotFile(path string) (*SlotFile, error) {
	if path == "" {
		return nil, errors.New("slot state needs a file path")
	}
	store := &SlotFile{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	var state slotState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("decode slot state %s: %w", path, err)
	}
	store.last = state.LastSlot
	return store, nil
}

func (s *SlotFile) LastSlot() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *SlotFile) SetLastSlot(slot time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := json.Marshal(slotState{LastSlot: slot})
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(s.path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	s.last = slot
	return nil
}
