package unusedpvc

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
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
		return nil, errors.New("SMTP refused the email")
	}
	return nil, nil
}

func TestRunLabelsOnlyNotifiedClaims(t *testing.T) {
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
	payloads := make(map[string][]notifiedClaim)
	labeler := &Labeler{clients: make(map[string]labelToolClient)}
	for _, cluster := range []string{"teh1", "teh2"} {
		labeler.clients[cluster] = labelCall(func(tool string, args map[string]any) (string, error) {
			claims, ok := args["claims"].([]notifiedClaim)
			if tool != "sync_unused_pvc_labels" || !ok || claims == nil {
				t.Fatalf("unexpected tool call %s: %+v", tool, args)
			}
			payloads[cluster] = claims
			return `{"labeled":0,"cleared":0,"skipped":0,"failed":0}`, nil
		})
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := Run(t.Context(), caller, []string{"teh1", "teh2"}, selectiveSender{}, labeler, 0, log)
	if err == nil || !strings.Contains(err.Error(), "SMTP refused") {
		t.Fatalf("expected failed delivery to be reported, got %v", err)
	}
	want := []notifiedClaim{{UID: "uid-notified", Team: "notified"}}
	if !slices.Equal(payloads["teh1"], want) {
		t.Fatalf("claims sent for teh1 = %+v, want %+v", payloads["teh1"], want)
	}
	if empty, seen := payloads["teh2"]; !seen || len(empty) != 0 {
		t.Fatalf("the empty cluster must still run label cleanup: %+v", payloads)
	}
}
