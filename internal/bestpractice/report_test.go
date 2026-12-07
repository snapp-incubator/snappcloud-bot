package bestpractice

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func finding(cluster, team, name string) Finding {
	return Finding{Rule: RuleMinAvailableAll, Severity: High, Cluster: cluster, Namespace: team + "-prod",
		Kind: "PodDisruptionBudget", Name: name, Team: team}
}

func TestIntersect(t *testing.T) {
	approved := []Finding{finding("a", "pay", "fixed"), finding("a", "pay", "still"), finding("b", "pay", "unread")}
	current := []Finding{finding("a", "pay", "still"), finding("a", "pay", "new")}
	send, resolved, held, unverified := Intersect(approved, current, map[string]bool{"a": true})
	if len(send) != 2 || send[0].Name != "still" || send[1].Name != "unread" {
		t.Errorf("send = %+v", send)
	}
	if resolved != 1 || held != 1 || unverified != 1 {
		t.Errorf("resolved=%d held=%d unverified=%d, want 1 1 1", resolved, held, unverified)
	}
}

func TestStoreLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bp.json")
	s := NewStore(path, 48*time.Hour)
	t0 := time.Date(2026, 10, 17, 20, 30, 0, 0, time.UTC)

	first := &Report{Findings: []Finding{finding("a", "pay", "x"), finding("a", "pay", "y")}, Scanned: []string{"a", "b"}}
	if sup, err := s.Add(first, t0); err != nil || len(sup) != 0 {
		t.Fatalf("add: %v %v", sup, err)
	}
	if first.ID == "" || first.Status != StatusPending || !first.Expires.Equal(t0.Add(48*time.Hour)) {
		t.Fatalf("first = %+v", first)
	}

	// A day later the first is still pending: a new build supersedes it.
	t1 := t0.Add(24 * time.Hour)
	second := &Report{Findings: []Finding{finding("a", "pay", "y"), finding("a", "pay", "z")}, Scanned: []string{"a"}}
	sup, err := s.Add(second, t1)
	if err != nil {
		t.Fatal(err)
	}
	if len(sup) != 1 || sup[0].ID != first.ID || sup[0].SupersededBy != second.ID {
		t.Errorf("superseded = %+v", sup)
	}
	if d := second.Diff; d.Previous != first.ID || d.New != 1 || d.Fixed != 1 {
		t.Errorf("diff = %+v, want +1 -1 against %s", d, first.ID)
	}

	// Persisted: a restart sees the same state.
	s2 := NewStore(path, 48*time.Hour)
	got, err := s2.Get(second.ID, t1)
	if err != nil || got.Status != StatusPending || len(got.Findings) != 2 {
		t.Fatalf("reloaded = %+v, %v", got, err)
	}
	if old, _ := s2.Get(first.ID, t1); old.Status != StatusExpired {
		t.Errorf("superseded report status = %s", old.Status)
	}

	// Past its expiry, a pending report can no longer be approved.
	if late, _ := s2.Get(second.ID, t1.Add(49*time.Hour)); late.Status != StatusExpired {
		t.Errorf("status after expiry = %s", late.Status)
	}
}

func TestOpenLongCountsFindingsThreeWeeksOld(t *testing.T) {
	s := NewStore("", 0)
	t0 := time.Now()
	for week := 0; week < 4; week++ {
		r := &Report{Findings: []Finding{finding("a", "pay", "old")}, Scanned: []string{"a"}}
		if week == 3 {
			r.Findings = append(r.Findings, finding("a", "pay", "fresh"))
		}
		if _, err := s.Add(r, t0.Add(time.Duration(week)*7*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if week == 3 && r.Diff.OpenLong != 1 {
			t.Errorf("openLong = %d, want 1", r.Diff.OpenLong)
		}
	}
}

func TestUpdateAbortsOnError(t *testing.T) {
	s := NewStore("", 0)
	r := &Report{}
	now := time.Now()
	_, _ = s.Add(r, now)
	_, err := s.Update(r.ID, now, func(r *Report) error {
		r.Status = StatusSent
		return context.Canceled
	})
	if got, _ := s.Get(r.ID, now); err == nil || got.Status != StatusPending {
		t.Errorf("a failed update must not apply: %v %s", err, got.Status)
	}
}
