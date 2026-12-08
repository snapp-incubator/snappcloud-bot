package bot

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/bestpractice"
	"github.com/snapp-incubator/snappcloud-bot/internal/mattermost"
	"github.com/snapp-incubator/snappcloud-bot/internal/unusedpvc"
)

type pvcFixture struct {
	svc   *Service
	mm    *reportMM
	mail  *fakeMailer
	store *unusedpvc.Store
	inv   unusedpvc.Inventory
	syncs int
}

func newPVCFixture(t *testing.T) *pvcFixture {
	t.Helper()
	store, err := unusedpvc.NewStore("", 0)
	if err != nil {
		t.Fatal(err)
	}
	f := &pvcFixture{
		mm:    &reportMM{email: "admin@snapp.cab"},
		mail:  &fakeMailer{},
		store: store,
		inv: unusedpvc.Inventory{
			Claims: []unusedpvc.Claim{
				{Cluster: "teh1", Team: "pay", Namespace: "pay-prod", Name: "old-disk"},
				{Cluster: "teh2", Team: "pay", Namespace: "pay-stage", Name: "db-0", ScaledBy: []string{"StatefulSet/db"}},
				{Cluster: "teh1", Team: "ops", Namespace: "ops-prod", Name: "unused-vol"},
			},
			Unowned: []unusedpvc.Claim{{Cluster: "teh1", Namespace: "orphan", Name: "unassigned"}},
			Admins: map[string][]string{
				"pay": {"alice@snapp.cab"},
				"ops": {"bob@snapp.cab"},
			},
			Scanned: []string{"teh1", "teh2"},
		},
	}
	resolver := scopeResolver{
		"admin@snapp.cab":   {"teh1": {ClusterWide: true}, "teh2": {ClusterWide: true}},
		"partial@snapp.cab": {"teh1": {ClusterWide: true}, "teh2": {Namespaces: []string{"app"}}},
		"tenant@snapp.cab":  {"teh1": {Namespaces: []string{"pay-prod"}}},
	}
	f.svc = New(f.mm, &fakeBrain{answer: "agent answer"}, resolver, Options{
		ConversationTTL: time.Hour,
		BotUsername:     "snappbot",
		RequireMention:  true,
		PVCReports: &PVCReportOptions{
			Store:        f.store,
			Collect:      func(context.Context) unusedpvc.Inventory { return f.inv },
			SyncLabels:   func(context.Context) map[string]string { f.syncs++; return nil },
			Clusters:     []string{"teh1", "teh2"},
			AdminChannel: adminChannel,
			Messenger:    f.mm,
			Mailer:       f.mail,
			Routing:      reportRouting,
			Location:     time.UTC,
			Pace:         time.Nanosecond,
			RetryWait:    time.Nanosecond,
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.svc.SetPVCRunner(syncRunner{})
	return f
}

func (f *pvcFixture) say(t *testing.T, sender, channel, msg string) string {
	t.Helper()
	f.mm.email = sender
	before := len(f.mm.in(channel))
	p := mattermost.Post{ID: "cmd", UserID: "u", ChannelID: channel, Message: "@snappbot " + msg, Mentioned: true}
	if err := f.svc.OnPost(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	posts := f.mm.in(channel)
	if len(posts) == before {
		return ""
	}
	return posts[len(posts)-1].msg
}

func (f *pvcFixture) latest(t *testing.T) unusedpvc.Report {
	t.Helper()
	r, ok := f.store.Latest(time.Now())
	if !ok {
		t.Fatal("no PVC report stored")
	}
	return r
}

func TestPVCReportRequiresAdminOnAllClustersAndPostsPreviewBeforeApprove(t *testing.T) {
	f := newPVCFixture(t)

	if got := f.say(t, "tenant@snapp.cab", adminChannel, "report run pvc"); !strings.Contains(got, "for cluster-admins") {
		t.Fatalf("tenant got %q", got)
	}
	if got := f.say(t, "partial@snapp.cab", adminChannel, "report run pvc"); !strings.Contains(got, "every configured PVC report cluster") {
		t.Fatalf("partial admin got %q", got)
	}
	if got := f.say(t, "admin@snapp.cab", "random", "report run pvc"); !strings.Contains(got, "report channel") {
		t.Fatalf("wrong channel got %q", got)
	}

	collects := 0
	origCollect := f.svc.pvc.Collect
	f.svc.pvc.Collect = func(ctx context.Context) unusedpvc.Inventory {
		collects++
		return origCollect(ctx)
	}

	reply := f.say(t, "admin@snapp.cab", adminChannel, "report run pvc")
	if !strings.Contains(reply, "nothing goes to any team until someone approves it") {
		t.Fatalf("unexpected run reply: %s", reply)
	}
	if f.syncs != 1 || collects != 1 {
		t.Fatalf("SyncLabels=%d Collect=%d, want 1 each", f.syncs, collects)
	}
	if len(f.mail.sent) != 0 {
		t.Fatalf("emails sent before approval: %+v", f.mail.sent)
	}

	r := f.latest(t)
	if r.Status != bestpractice.StatusPending || r.RootID == "" {
		t.Fatalf("unexpected report state: %+v", r)
	}

	preview := f.say(t, "admin@snapp.cab", adminChannel, "report preview "+r.ID+" ops")
	for _, want := range []string{"**To:** tech-ems@snapp.cab", "**Cc:** cto@snapp.cab", "(other teams)", "unused-vol"} {
		if !strings.Contains(preview, want) {
			t.Errorf("preview missing %q:\n%s", want, preview)
		}
	}

	// Mutate live inventory before approval; approval sends the previewed claims without re-checking.
	f.inv.Claims = []unusedpvc.Claim{
		{Cluster: "teh1", Team: "pay", Namespace: "pay-prod", Name: "brand-new"},
	}

	approveReply := f.say(t, "admin@snapp.cab", adminChannel, "report approve "+r.ID)
	if !strings.Contains(approveReply, "Approved") {
		t.Fatalf("unexpected approve reply: %s", approveReply)
	}
	if collects != 1 {
		t.Fatalf("Collect called %d times after approve, want 1", collects)
	}

	sent := f.latest(t)
	if sent.Status != bestpractice.StatusSent || sent.Delivery == nil {
		t.Fatalf("unexpected delivery: %+v", sent.Delivery)
	}
	pay := f.mail.to("alice@snapp.cab")
	others := f.mail.to("tech-ems@snapp.cab")
	if len(pay) != 1 || len(others) != 1 || len(f.mail.to("bob@snapp.cab")) != 0 {
		t.Fatalf("unexpected mail counts: pay=%d others=%d bob=%d", len(pay), len(others), len(f.mail.to("bob@snapp.cab")))
	}
	if !slices.Equal(pay[0].Cc, []string{"cto@snapp.cab"}) || !slices.Equal(others[0].Cc, []string{"cto@snapp.cab"}) {
		t.Fatalf("missing CC: pay=%v others=%v", pay[0].Cc, others[0].Cc)
	}
	if !strings.Contains(pay[0].Text, "old-disk") || !strings.Contains(pay[0].Text, "db-0") || strings.Contains(pay[0].Text, "brand-new") {
		t.Fatalf("unexpected claims in pay email:\n%s", pay[0].Text)
	}
}

func TestPVCReportExcludeRejectResendAndStatus(t *testing.T) {
	f := newPVCFixture(t)

	// Run 1: exclude + reject.
	f.say(t, "admin@snapp.cab", adminChannel, "report run pvc")
	id1 := f.latest(t).ID
	if got := f.say(t, "admin@snapp.cab", adminChannel, "report exclude "+id1+" ops"); !strings.Contains(got, "goes to 1 teams") {
		t.Fatalf("exclude reply = %q", got)
	}
	if got := f.say(t, "admin@snapp.cab", adminChannel, "report preview "+id1+" ops"); !strings.Contains(got, "excluded") {
		t.Fatalf("excluded preview = %q", got)
	}
	if got := f.say(t, "admin@snapp.cab", adminChannel, "report reject "+id1); !strings.Contains(got, "Rejected") {
		t.Fatalf("reject reply = %q", got)
	}
	if got := f.say(t, "admin@snapp.cab", adminChannel, "report status"); !strings.Contains(got, "rejected") {
		t.Fatalf("status after reject = %q", got)
	}

	// Run 2: rate-limit first email, then resend.
	f.say(t, "admin@snapp.cab", adminChannel, "report run pvc")
	id2 := f.latest(t).ID
	f.mail.rateLimited = 1 + reportRetries
	f.say(t, "admin@snapp.cab", adminChannel, "report approve "+id2)
	if d := f.latest(t).Delivery; !slices.Equal(d.SendFailed, []string{"pay"}) {
		t.Fatalf("expected pay to fail delivery, got %+v", d)
	}
	if got := f.say(t, "admin@snapp.cab", adminChannel, "report resend "+id2); !strings.Contains(got, "Sending again pay") {
		t.Fatalf("resend reply = %q", got)
	}
	r := f.latest(t)
	if !slices.Equal(r.Delivery.Sent, []string{bestpractice.OthersName, "pay"}) || len(r.Delivery.SendFailed) != 0 {
		t.Fatalf("after resend delivery = %+v", r.Delivery)
	}
}
