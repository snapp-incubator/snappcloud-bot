package unusedpvc

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/snapp-incubator/snappcloud-bot/internal/mail"
)

type fakeCaller map[string]map[string]string

func (f fakeCaller) CallSystemTool(_ context.Context, cluster, tool string, _ map[string]any) (string, error) {
	raw, ok := f[cluster][tool]
	if !ok {
		return "", fmt.Errorf("unavailable: %s/%s", cluster, tool)
	}
	return raw, nil
}

type recordingSender struct {
	messages []mail.Message
}

func (s *recordingSender) Send(_ context.Context, msg mail.Message) ([]string, error) {
	s.messages = append(s.messages, msg)
	return nil, nil
}

func TestRunUsesOnlyThatClustersTeamAdmins(t *testing.T) {
	caller := fakeCaller{
		"teh1": {
			"unused_pvc_audit": `{"items":[
				{"namespace":"app","name":"old-disk","team":"pay"},
				{"namespace":"stage","name":"data-db-0","team":"pay","scaledBy":["StatefulSet/db"]},
				{"namespace":"other","name":"unassigned"}
			]}`,
			"list_teams": `{"teams":[{"team":"pay","admins":["admin-a@example.com"]}]}`,
		},
		"teh2": {
			"unused_pvc_audit": `{"items":[
				{"namespace":"prod","name":"prod-disk","team":"pay"},
				{"namespace":"tools","name":"private-disk","team":"tools"}
			]}`,
			"list_teams": `{"teams":[{"team":"pay","admins":["admin-b@example.com"]}]}`,
		},
		"empty": {
			"unused_pvc_audit": `{"items":[]}`,
		},
		"inaccessible": {
			"unused_pvc_audit": `{"items":[{"namespace":"test","name":"disk","team":"pay"}]}`,
		},
	}
	sender := &recordingSender{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cc := []string{"storage@example.com", "ops@example.com"}
	_, err := Run(t.Context(), caller, sender, nil, Options{
		Clusters: []string{"teh1", "inaccessible", "teh2", "empty"}, Cc: cc,
	}, log)
	if err == nil {
		t.Fatal("expected a warning for each unroutable cluster or finding")
	}
	for _, want := range []string{"no owning team", "no admins for team", "inaccessible: list_teams"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing warning %q in %v", want, err)
		}
	}
	if len(sender.messages) != 2 {
		t.Fatalf("sent %d messages, want 2", len(sender.messages))
	}
	first, second := sender.messages[0], sender.messages[1]
	if !slices.Equal(first.To, []string{"admin-a@example.com"}) ||
		!slices.Equal(second.To, []string{"admin-b@example.com"}) {
		t.Fatalf("unexpected PVC recipients: %v, %v", first.To, second.To)
	}
	for _, msg := range sender.messages {
		if !slices.Equal(msg.Cc, cc) {
			t.Fatalf("CC = %v, want %v", msg.Cc, cc)
		}
	}
	if first.Subject != "[teh1] Unused PVC report for pay" {
		t.Errorf("unexpected subject: %q", first.Subject)
	}
	for _, want := range []string{
		"Namespace | PVC | Reason | Workload",
		"app | old-disk | No workload reference | —",
		"stage | data-db-0 | Workload scaled to zero | StatefulSet db",
	} {
		if !strings.Contains(first.Text, want) {
			t.Errorf("plain-text table is missing %q: %s", want, first.Text)
		}
	}
	for _, want := range []string{
		"<table", ">Namespace</th>", ">PVC</th>", ">Reason</th>", ">Workload</th>",
		">app</td>", ">old-disk</td>", ">No workload reference</td>",
		">stage</td>", ">data-db-0</td>", ">Workload scaled to zero</td>", ">StatefulSet db</td>",
	} {
		if !strings.Contains(first.HTML, want) {
			t.Errorf("HTML table is missing %q: %s", want, first.HTML)
		}
	}
	for _, bodies := range [][2]string{{first.Text, second.Text}, {first.HTML, second.HTML}} {
		a, b := bodies[0], bodies[1]
		if !strings.Contains(a, "will be automatically deleted in two weeks") || !strings.Contains(a, "Cloud Service Desk") {
			t.Errorf("email is missing the deletion notice or support instructions: %s", a)
		}
		if strings.Contains(a, "prod-disk") || strings.Contains(a, "unassigned") ||
			strings.Contains(b, "old-disk") || strings.Contains(b, "private-disk") ||
			!strings.Contains(b, "prod-disk") {
			t.Fatalf("claims went to the wrong recipients: %s\n%s", a, b)
		}
	}
}

func TestNoticeEmailEscapesTableValues(t *testing.T) {
	msg := noticeMessage("teh1", "pay&test", nil, []claim{{
		Namespace: "app", Name: "disk<a>", ScaledBy: []string{"StatefulSet/db&test", "Deployment/web"},
	}})
	if !strings.Contains(msg.HTML, "pay&amp;test") || !strings.Contains(msg.HTML, "disk&lt;a&gt;") ||
		!strings.Contains(msg.HTML, "StatefulSet db&amp;test, Deployment web") {
		t.Errorf("HTML values were not escaped: %s", msg.HTML)
	}
	if !strings.Contains(msg.Text, "1 unused persistent volume claim (PVC)") ||
		!strings.Contains(msg.Text, "disk<a>") {
		t.Errorf("unexpected plain text: %s", msg.Text)
	}
}

func TestRunRoutesTheSameTeamReportsOnlyToRequester(t *testing.T) {
	const requester = "requester@example.com"
	caller := fakeCaller{
		"teh1": {
			"unused_pvc_audit": `{"items":[{"namespace":"app","name":"disk","team":"pay"},{"namespace":"app","name":"data-db","team":"core"}]}`,
			"list_teams":       `{"teams":[{"team":"pay","admins":["pay@example.com"]},{"team":"core","admins":["core@example.com"]}]}`,
		},
		"teh2": {"unused_pvc_audit": `{"items":[]}`},
	}
	sender := &recordingSender{}
	opts := Options{Clusters: []string{"teh1", "teh2"}, Cc: []string{"ops@example.com"}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if sent, err := Run(t.Context(), caller, sender, nil, opts, log); err != nil || sent != 2 {
		t.Fatalf("scheduled run: sent %d, error %v", sent, err)
	}
	scheduled := sender.messages
	sender.messages = nil
	var labeled []string
	labels := &Labeler{clients: make(map[string]labelToolClient)}
	for _, cluster := range opts.Clusters {
		labels.clients[cluster] = labelCall(func(tool string, _ map[string]any) (string, error) {
			if tool != labelTool || len(sender.messages) != 0 {
				t.Fatalf("unexpected label tool call %q, sent %d messages", tool, len(sender.messages))
			}
			labeled = append(labeled, cluster)
			return `{"labeled":1,"cleared":0,"failed":0}`, nil
		})
	}
	opts.Recipient = requester
	sent, err := Run(t.Context(), caller, sender, labels, opts, log)
	if err != nil || sent != 2 || len(sender.messages) != 2 || !slices.Equal(labeled, opts.Clusters) {
		t.Fatalf("manual run: sent %d, labeled %v, error %v", sent, labeled, err)
	}
	for i, msg := range sender.messages {
		want := scheduled[i]
		if !slices.Equal(msg.To, []string{requester}) || len(msg.Cc) != 0 {
			t.Fatalf("test report recipients: To %v, Cc %v", msg.To, msg.Cc)
		}
		if msg.Subject != want.Subject || msg.Text != want.Text || msg.HTML != want.HTML {
			t.Fatal("manual report does not match the scheduled team report")
		}
	}
}
