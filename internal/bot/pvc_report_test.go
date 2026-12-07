package bot

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/snapp-incubator/snappcloud-bot/internal/mattermost"
)

func TestPVCReportTestUsesClusterAdminsProfileEmail(t *testing.T) {
	const address = "admin@example.com"
	mm := &pardisMattermost{fakeMM: fakeMM{email: address}}
	brain := &fakeBrain{}
	resolver := scopeResolver{
		"admin-sso@example.com": {"teh1": {ClusterWide: true}},
		"tenant@example.com":    {"teh1": {Namespaces: []string{"app"}}},
	}
	svc := New(mm, brain, resolver, Options{
		BotUsername: "snappbot", RequireMention: true,
		IdentityMap: map[string]string{address: "admin-sso@example.com"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var sent []string
	svc.SetPVCEmailTest(func(_ context.Context, to string) error {
		sent = append(sent, to)
		return nil
	})

	p := mattermost.Post{UserID: "admin-id", ChannelID: "c1", Message: "@snappbot pvc report test", Mentioned: true}
	say := func() string {
		t.Helper()
		before := len(mm.posted)
		if err := svc.OnPost(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		if len(mm.posted) != before+1 {
			t.Fatal("expected one bot reply")
		}
		return mm.posted[before]
	}
	if got := say(); !strings.Contains(got, "I sent a sample") {
		t.Errorf("admin whose profile had no verification flag got %q", got)
	}
	if got := svc.sendPVCEmailTest(t.Context(), p, mattermost.User{ID: "other-user", Email: address}, "admin-sso@example.com"); !strings.Contains(got, "couldn't confirm") {
		t.Errorf("mismatched Mattermost account got %q", got)
	}
	if got := svc.sendPVCEmailTest(t.Context(), p, mattermost.User{ID: p.UserID, Email: "bad address"}, "admin-sso@example.com"); !strings.Contains(got, "valid email address") {
		t.Errorf("invalid email address got %q", got)
	}
	mm.email = "tenant@example.com"
	if got := say(); !strings.Contains(got, "for cluster admins") {
		t.Errorf("tenant got %q", got)
	}
	if !slices.Equal(sent, []string{address}) || brain.called {
		t.Fatalf("recipients = %v, agent called = %t", sent, brain.called)
	}
}
