package unusedpvc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/snapp-incubator/snappcloud-bot/internal/mail"
)

type labelTransport func(*http.Request) (*http.Response, error)

func (f labelTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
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
	token := strings.Repeat("x", 32)
	labeler, err := NewLabeler(map[string]string{
		"teh1": "https://teh1.example.com/storage/unused-pvc-labels",
		"teh2": "https://teh2.example.com/storage/unused-pvc-labels",
	}, token)
	if err != nil {
		t.Fatal(err)
	}
	payloads := make(map[string][]notifiedClaim)
	labeler.client.Transport = labelTransport(func(r *http.Request) (*http.Response, error) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+token || r.Method != http.MethodPost {
			t.Error("label endpoints require an authenticated POST")
		}
		var body struct {
			Claims []notifiedClaim `json:"claims"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		if body.Claims == nil {
			t.Error("empty claims must be a JSON array")
		}
		payloads[r.URL.Host] = body.Claims
		return &http.Response{StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(`{"labeled":0,"cleared":0,"skipped":0,"failed":0}`)),
		}, nil
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	err = Run(t.Context(), caller, []string{"teh1", "teh2"}, selectiveSender{}, labeler, 0, log)
	if err == nil || !strings.Contains(err.Error(), "SMTP refused") {
		t.Fatalf("expected failed delivery to be reported, got %v", err)
	}
	want := []notifiedClaim{{UID: "uid-notified", Team: "notified"}}
	if !slices.Equal(payloads["teh1.example.com"], want) {
		t.Fatalf("claims sent for teh1 = %+v, want %+v", payloads["teh1.example.com"], want)
	}
	if empty, seen := payloads["teh2.example.com"]; !seen || len(empty) != 0 {
		t.Fatalf("the empty cluster must still run label cleanup: %+v", payloads)
	}
}
