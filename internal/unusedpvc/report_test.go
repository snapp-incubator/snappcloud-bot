package unusedpvc

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/bestpractice"
)

type fakeCaller map[string]map[string]string

func (f fakeCaller) CallSystemTool(_ context.Context, cluster, tool string, _ map[string]any) (string, error) {
	raw, ok := f[cluster][tool]
	if !ok {
		return "", fmt.Errorf("unavailable: %s/%s", cluster, tool)
	}
	return raw, nil
}

func TestCollectMergesAdminsAndIsolatesFailedClusters(t *testing.T) {
	caller := fakeCaller{
		"teh1": {
			"unused_pvc_audit": `{"items":[
				{"namespace":"app","name":"old-disk","team":"pay"},
				{"namespace":"stage","name":"data-db-0","team":"pay","scaledBy":["StatefulSet/db"]},
				{"namespace":"box-ns","name":"box-vol","team":"box"},
				{"namespace":"other","name":"unassigned"}
			]}`,
			"list_teams": `{"teams":[
				{"team":"pay","admins":["admin-a@example.com"]},
				{"team":"box","admins":["a@example.com","b@example.com"]}
			]}`,
		},
		"teh2": {
			"unused_pvc_audit": `{"items":[
				{"namespace":"prod","name":"prod-disk","team":"pay"},
				{"namespace":"ai-ns","name":"ai-vol","team":"box-ai"}
			]}`,
			"list_teams": `{"teams":[
				{"team":"pay","admins":["Admin-B@example.com","admin-a@example.com"]},
				{"team":"box-ai","admins":["b@example.com","c@example.com"]}
			]}`,
		},
		"empty": {
			"unused_pvc_audit": `{"items":[]}`,
		},
		"inaccessible": {
			"unused_pvc_audit": `{"items":[{"namespace":"test","name":"disk","team":"pay"}]}`,
		},
	}

	inv := Collect(t.Context(), caller, []string{"teh1", "inaccessible", "teh2", "empty"})
	if !slices.Equal(inv.Scanned, []string{"empty", "teh1", "teh2"}) {
		t.Fatalf("scanned = %v", inv.Scanned)
	}
	if !strings.Contains(inv.Failed["inaccessible"], "list_teams") {
		t.Fatalf("failed = %v", inv.Failed)
	}
	if len(inv.Unowned) != 1 || inv.Unowned[0].Name != "unassigned" {
		t.Fatalf("unowned = %+v", inv.Unowned)
	}
	if !slices.Equal(inv.Admins["pay"], []string{"admin-a@example.com", "admin-b@example.com"}) {
		t.Fatalf("pay admins = %v", inv.Admins["pay"])
	}

	routing := bestpractice.Routing{
		Groups: [][]string{{"box", "box-ai"}, {"pay"}, {"quiet"}},
		Others: []string{"tech-ems@example.com"},
		Cc:     []string{"storage@example.com"},
	}
	ms := Mailings(routing, inv.Claims, inv.Admins)
	if len(ms) != 2 {
		t.Fatalf("mailings = %+v", ms)
	}
	box, pay := ms[0], ms[1]
	if !slices.Equal(box.To, []string{"a@example.com", "b@example.com", "c@example.com"}) ||
		!slices.Equal(pay.To, []string{"admin-a@example.com", "admin-b@example.com"}) {
		t.Fatalf("unexpected To: box=%v pay=%v", box.To, pay.To)
	}

	msg := NoticeMessage(pay.Teams, pay.To, pay.Cc, pay.Items)
	if msg.Subject != "Unused PVC report for pay" || !slices.Equal(msg.Cc, routing.Cc) {
		t.Fatalf("subject=%q cc=%v", msg.Subject, msg.Cc)
	}
	for _, want := range []string{
		"Cluster | Team | Namespace | PVC | Reason | Workload",
		"teh1 | pay | app | old-disk | No workload reference | —",
		"teh1 | pay | stage | data-db-0 | Workload scaled to zero | StatefulSet db",
		"teh2 | pay | prod | prod-disk | No workload reference | —",
	} {
		if !strings.Contains(msg.Text, want) {
			t.Errorf("plain-text table missing %q:\n%s", want, msg.Text)
		}
	}
	for _, want := range []string{
		"<table", ">Cluster</th>", ">Team</th>", ">Namespace</th>", ">PVC</th>", ">Reason</th>", ">Workload</th>",
		">teh1</td>", ">teh2</td>", ">pay</td>", ">old-disk</td>", ">StatefulSet db</td>",
	} {
		if !strings.Contains(msg.HTML, want) {
			t.Errorf("HTML table missing %q:\n%s", want, msg.HTML)
		}
	}
}

func TestIntersectDropsResolvedHoldsNewAndKeepsUnverified(t *testing.T) {
	approved := []Claim{
		{Cluster: "teh1", Namespace: "app", Name: "still-unused", Team: "pay"},
		{Cluster: "teh1", Namespace: "app", Name: "now-used", Team: "pay"},
		{Cluster: "teh2", Namespace: "prod", Name: "unverified-disk", Team: "pay"},
	}
	current := []Claim{
		{Cluster: "teh1", Namespace: "app", Name: "still-unused", Team: "pay"},
		{Cluster: "teh1", Namespace: "app", Name: "brand-new", Team: "pay"},
	}
	send, resolved, held, unverified := Intersect(approved, current, map[string]bool{"teh1": true})
	if resolved != 1 || held != 1 || unverified != 1 || len(send) != 2 {
		t.Fatalf("send=%+v resolved=%d held=%d unverified=%d", send, resolved, held, unverified)
	}
}

func TestStorePersistsReportsAndLegacySlotFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unused-pvcs.json")
	slot := time.Date(2026, 12, 6, 6, 0, 0, 0, time.UTC)
	if err := os.WriteFile(path, []byte(`{"lastSlot":"2026-12-06T06:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := NewStore(path, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !s.LastSlot().Equal(slot) {
		t.Fatalf("LastSlot = %v, want %v", s.LastSlot(), slot)
	}

	now := slot.Add(time.Hour)
	first := &Report{Claims: []Claim{{Cluster: "teh1", Namespace: "ns", Name: "pvc-1", Team: "pay"}}, Scanned: []string{"teh1"}}
	if sup, err := s.Add(first, now); err != nil || len(sup) != 0 || !strings.HasPrefix(first.ID, "pvc-") {
		t.Fatalf("first Add: sup=%+v err=%v id=%q", sup, err, first.ID)
	}

	second := &Report{Claims: []Claim{{Cluster: "teh1", Namespace: "ns", Name: "pvc-2", Team: "pay"}}, Scanned: []string{"teh1"}}
	sup, err := s.Add(second, now.Add(time.Minute))
	if err != nil || len(sup) != 1 || sup[0].ID != first.ID {
		t.Fatalf("second Add: sup=%+v err=%v", sup, err)
	}

	reloaded, err := NewStore(path, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	gotFirst, err := reloaded.Get(first.ID, now.Add(2*time.Minute))
	if err != nil || gotFirst.Status != bestpractice.StatusExpired || gotFirst.SupersededBy != second.ID {
		t.Fatalf("reloaded first = %+v, err=%v", gotFirst, err)
	}
	gotSecond, ok := reloaded.Latest(now.Add(26 * time.Hour))
	if !ok || gotSecond.Status != bestpractice.StatusExpired {
		t.Fatalf("expired latest = %+v (ok=%v)", gotSecond, ok)
	}
}

func TestPreviewRenderingAndNoticeEscaping(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	r := Report{
		ID:      "pvc-abcd",
		Created: now,
		Expires: now.Add(48 * time.Hour),
		Status:  bestpractice.StatusPending,
		Claims: []Claim{
			{Cluster: "teh1", Team: "pay", Namespace: "app", Name: "old-disk"},
			{Cluster: "teh2", Team: "ride", Namespace: "ns", Name: "r-disk"},
		},
		Unowned:     []Claim{{Cluster: "teh1", Namespace: "other", Name: "unassigned"}},
		Admins:      map[string][]string{"pay": {"pay@example.com"}},
		Scanned:     []string{"teh1", "teh2"},
		Failed:      map[string]string{"ts2": "dial timeout"},
		LabelErrors: map[string]string{"teh1": "label timeout"},
	}
	rt := bestpractice.Routing{
		Groups: [][]string{{"pay"}},
		Others: []string{"ems@example.com"},
		Cc:     []string{"cto@example.com"},
	}
	root := PreviewRoot(r, rt, time.UTC)
	for _, want := range []string{"Unused PVC report `pvc-abcd`", "2 unused PVCs for 2 teams in 2 emails", "1 with no owning team", "1 failed: ts2", "report approve pvc-abcd"} {
		if !strings.Contains(root, want) {
			t.Errorf("PreviewRoot missing %q:\n%s", want, root)
		}
	}
	detail := PreviewDetail(r, rt)
	for _, want := range []string{"| pay | pay | 1 | pay@example.com |", "| other teams | 1 teams in no group | 1 | ems@example.com |", "unassigned", "label timeout", "dial timeout"} {
		if !strings.Contains(detail, want) {
			t.Errorf("PreviewDetail missing %q:\n%s", want, detail)
		}
	}

	msg := NoticeMessage([]string{"pay&test"}, nil, nil, []Claim{{
		Cluster: "teh<1>", Namespace: "app", Name: "disk<a>", Team: "pay&test", ScaledBy: []string{"StatefulSet/db&test", "Deployment/web"},
	}})
	if !strings.Contains(msg.HTML, "teh&lt;1&gt;") || !strings.Contains(msg.HTML, "pay&amp;test") || !strings.Contains(msg.HTML, "disk&lt;a&gt;") ||
		!strings.Contains(msg.HTML, "StatefulSet db&amp;test, Deployment web") {
		t.Errorf("HTML values were not escaped: %s", msg.HTML)
	}
	many := NoticeMessage([]string{"a", "b", "c", "d"}, nil, nil, []Claim{
		{Cluster: "teh1", Team: "a", Namespace: "ns", Name: "pvc-1"},
		{Cluster: "teh2", Team: "b", Namespace: "ns", Name: "pvc-2"},
	})
	if many.Subject != "Unused PVC report for 4 teams" || !strings.Contains(many.Text, "Hi teams,") {
		t.Errorf("many teams subject/greeting = %q\n%s", many.Subject, many.Text)
	}
}
