package bot

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/mattermost"
	"github.com/snapp-incubator/snappcloud-bot/internal/schedule"
)

type pvcMattermost struct {
	pardisMattermost
	replies chan string
}

func (m *pvcMattermost) CreatePost(_ context.Context, _, message, _ string) error {
	m.replies <- message
	return nil
}

func TestReportRunPVCUsesRequestersProfileAndChecksAllClusters(t *testing.T) {
	const address = "profile@example.com"
	const identity = "admin-sso@example.com"
	mm := &pvcMattermost{
		pardisMattermost: pardisMattermost{fakeMM: fakeMM{email: "partial@example.com"}},
		replies:          make(chan string, 8),
	}
	resolver := scopeResolver{
		"partial@example.com": {"teh1": {ClusterWide: true}, "teh2": {Namespaces: []string{"app"}}},
		identity:              {"teh1": {ClusterWide: true}, "teh2": {ClusterWide: true}},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := New(mm, &fakeBrain{}, resolver, Options{
		BotUsername: "snappbot", RequireMention: true, IdentityMap: map[string]string{address: identity},
	}, log)
	runner := schedule.NewSlotRunner(nil, nil, nil, schedule.SlotRunnerOptions{}, log)
	go runner.Start(t.Context())
	sent := make(chan string, 1)
	unblock := make(chan struct{})
	svc.SetPVCReport(runner, []string{"teh1", "teh2"}, func(ctx context.Context, to string) (int, error) {
		sent <- to
		select {
		case <-unblock:
			return 2, nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	})

	p := mattermost.Post{UserID: "admin-id", ChannelID: "c1", Message: "@snappbot report run pvc", Mentioned: true}
	say := func() string {
		t.Helper()
		if err := svc.OnPost(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		return <-mm.replies
	}
	if got := say(); !strings.Contains(got, "every configured PVC report cluster") {
		t.Fatalf("partial access got %q", got)
	}
	if got := svc.runPVCReport(t.Context(), p, mattermost.User{ID: "other-user", Email: address}, identity); !strings.Contains(got, "couldn't confirm") {
		t.Errorf("mismatched Mattermost account got %q", got)
	}
	if got := svc.runPVCReport(t.Context(), p, mattermost.User{ID: p.UserID, Email: "bad address"}, identity); !strings.Contains(got, "valid email address") {
		t.Errorf("invalid email address got %q", got)
	}

	mm.email = address
	for deadline := time.Now().Add(time.Second); ; {
		got := say()
		if strings.Contains(got, "is running") {
			break
		}
		if !strings.Contains(got, "could not start") || time.Now().After(deadline) {
			t.Fatalf("admin got %q", got)
		}
		time.Sleep(time.Millisecond)
	}
	if got := say(); !strings.Contains(got, "already running") {
		t.Errorf("second request got %q", got)
	}
	select {
	case to := <-sent:
		if to != address {
			t.Errorf("recipient = %q, want Mattermost profile address", to)
		}
	case <-time.After(time.Second):
		t.Fatal("PVC run was not called")
	}
	close(unblock)
	select {
	case reply := <-mm.replies:
		if !strings.Contains(reply, "sent 2 team report email") {
			t.Errorf("unexpected completion message: %s", reply)
		}
	case <-time.After(time.Second):
		t.Fatal("missing completion message")
	}
}
