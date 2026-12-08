package unusedpvc

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/bestpractice"
)

// keepReports bounds the PVC report history kept on disk.
const keepReports = 6

// Report is one unused PVC scan and its approval/delivery lifecycle.
type Report struct {
	ID           string                 `json:"id"`
	Created      time.Time              `json:"created"`
	Expires      time.Time              `json:"expires"`
	Status       bestpractice.Status    `json:"status"`
	Claims       []Claim                `json:"claims"`
	Unowned      []Claim                `json:"unowned,omitempty"`
	Admins       map[string][]string    `json:"admins"`
	Scanned      []string               `json:"scanned"`
	Failed       map[string]string      `json:"failed,omitempty"`
	LabelErrors  map[string]string      `json:"labelErrors,omitempty"`
	Excluded     []string               `json:"excluded,omitempty"`
	RootID       string                 `json:"root,omitempty"`
	DecidedBy    string                 `json:"decidedBy,omitempty"`
	DecidedAt    time.Time              `json:"decidedAt,omitempty"`
	SupersededBy string                 `json:"supersededBy,omitempty"`
	Delivery     *bestpractice.Delivery `json:"delivery,omitempty"`
}

// Teams returns the owning teams in this report, excluding excluded ones, sorted.
func (r Report) Teams() []string {
	seen := map[string]bool{}
	for _, c := range r.Claims {
		if c.Team != "" && !slices.Contains(r.Excluded, c.Team) {
			seen[c.Team] = true
		}
	}
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// Sendable returns the claims that go to teams: owned and not excluded.
func (r Report) Sendable() []Claim {
	var out []Claim
	for _, c := range r.Claims {
		if c.Team != "" && !slices.Contains(r.Excluded, c.Team) {
			out = append(out, c)
		}
	}
	return out
}

// Store persists PVC reports and the last scheduled slot so restarts neither
// lose pending reports nor run a slot twice. It implements schedule.SlotStore.
type Store struct {
	path        string
	expireAfter time.Duration
	mu          sync.Mutex
	st          storeState
}

type storeState struct {
	Reports  []*Report `json:"reports,omitempty"`
	LastSlot time.Time `json:"lastSlot"`
}

// NewStore loads path ("" = memory only). expireAfter bounds how long a report
// waits for approval (default 48h). Existing slot-only files with just lastSlot
// load cleanly.
func NewStore(path string, expireAfter time.Duration) (*Store, error) {
	if expireAfter <= 0 {
		expireAfter = 48 * time.Hour
	}
	s := &Store{path: path, expireAfter: expireAfter}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err == nil {
			if err := json.Unmarshal(data, &s.st); err != nil {
				return nil, err
			}
		}
	}
	return s, nil
}

// Add stores a new report as pending, filling its id and expiry, and marks any
// still-pending report as expired and superseded.
func (s *Store) Add(r *Report, now time.Time) (superseded []Report, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.newID()
	if err != nil {
		return nil, err
	}
	r.ID = id
	r.Created = now
	r.Expires = now.Add(s.expireAfter)
	r.Status = bestpractice.StatusPending

	for _, old := range s.st.Reports {
		s.expire(old, now)
		if old.Status == bestpractice.StatusPending {
			old.Status = bestpractice.StatusExpired
			old.SupersededBy = r.ID
			superseded = append(superseded, *old)
		}
	}
	s.st.Reports = append(s.st.Reports, r)
	if len(s.st.Reports) > keepReports {
		s.st.Reports = s.st.Reports[len(s.st.Reports)-keepReports:]
	}
	return superseded, s.flush()
}

func (s *Store) expire(r *Report, now time.Time) {
	if r.Status == bestpractice.StatusPending && now.After(r.Expires) {
		r.Status = bestpractice.StatusExpired
	}
}

// Get returns a report by id.
func (s *Store) Get(id string, now time.Time) (Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.st.Reports {
		if r.ID == id {
			s.expire(r, now)
			return *r, nil
		}
	}
	return Report{}, bestpractice.ErrNotFound
}

// Latest returns the newest report.
func (s *Store) Latest(now time.Time) (Report, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.st.Reports) == 0 {
		return Report{}, false
	}
	r := s.st.Reports[len(s.st.Reports)-1]
	s.expire(r, now)
	return *r, true
}

// Update changes a report under the lock and persists it. fn's error aborts the change.
func (s *Store) Update(id string, now time.Time, fn func(*Report) error) (Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.st.Reports {
		if r.ID != id {
			continue
		}
		s.expire(r, now)
		cp := *r
		if err := fn(&cp); err != nil {
			return *r, err
		}
		*r = cp
		return cp, s.flush()
	}
	return Report{}, bestpractice.ErrNotFound
}

// LastSlot returns the timer slot that last fired or was skipped.
func (s *Store) LastSlot() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.LastSlot
}

// SetLastSlot records a timer slot as handled.
func (s *Store) SetLastSlot(t time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.st.LastSlot
	s.st.LastSlot = t
	if err := s.flush(); err != nil {
		s.st.LastSlot = prev
		return err
	}
	return nil
}

func (s *Store) flush() error {
	if s.path == "" {
		return nil
	}
	data, err := json.Marshal(s.st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) newID() (string, error) {
	suffix, err := bestpractice.NewReportID(4, func(candidate string) bool {
		id := "pvc-" + candidate
		for _, r := range s.st.Reports {
			if r.ID == id {
				return true
			}
		}
		return false
	})
	if err != nil {
		return "", err
	}
	return "pvc-" + suffix, nil
}
