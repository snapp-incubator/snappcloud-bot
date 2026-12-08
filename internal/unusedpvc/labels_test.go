package unusedpvc

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/snapp-incubator/snappcloud-bot/internal/mail"
)

type labelCall func(string, map[string]any) (string, error)

func (f labelCall) CallTool(_ context.Context, tool string, args map[string]any) (string, error) {
	return f(tool, args)
}

type selectiveSender struct{}

func (selectiveSender) Send(_ context.Context, msg mail.Message) ([]string, error) {
	if msg.To[0] == "failed@example.com" {
		return []string{"failed@example.com"}, nil // SMTP accepted the CC copy only.
	}
	return nil, nil
}

func TestRunLabelsIndependentlyOfEmail(t *testing.T) {
	caller := fakeCaller{
		"teh1": {
			"unused_pvc_audit": `{"items":[
				{"namespace":"app","name":"disk","uid":"uid-notified","team":"notified"},
				{"namespace":"app","name":"second","uid":"uid-failed","team":"failed"},
				{"namespace":"unowned","name":"disk","uid":"uid-unowned"}
			]}`,
			"list_teams": `{"teams":[
				{"team":"notified","admins":["notified@example.com"]},
				{"team":"failed","admins":["failed@example.com"]}
			]}`,
		},
		"teh2": {"unused_pvc_audit": `{"items":[]}`},
	}
	calls := make(map[string]int)
	labeler := &Labeler{clients: make(map[string]labelToolClient)}
	for _, cluster := range []string{"teh1", "teh2"} {
		labeler.clients[cluster] = labelCall(func(tool string, args map[string]any) (string, error) {
			if tool != "sync_unused_pvc_labels" || len(args) != 0 {
				t.Fatalf("unexpected tool call %s: %+v", tool, args)
			}
			calls[cluster]++
			return `{"labeled":0,"cleared":0,"failed":0}`, nil
		})
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	clusters := []string{"teh1", "teh2"}
	err := Run(t.Context(), caller, clusters, []string{"ops@example.com"}, selectiveSender{}, labeler, 0, log)
	if err == nil || !strings.Contains(err.Error(), "1 recipients rejected") {
		t.Fatalf("expected failed delivery to be reported, got %v", err)
	}
	if calls["teh1"] != 1 || calls["teh2"] != 1 {
		t.Fatalf("expected label sync on both clusters, got %v", calls)
	}
	if err := Run(t.Context(), nil, clusters, nil, nil, labeler, 0, log); err != nil {
		t.Fatal(err)
	}
	if calls["teh1"] != 2 || calls["teh2"] != 2 {
		t.Fatalf("expected label sync with no mailer, got %v", calls)
	}
}
