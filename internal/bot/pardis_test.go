package bot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/botoauth"
	"github.com/snapp-incubator/snappcloud-bot/internal/brain"
	"github.com/snapp-incubator/snappcloud-bot/internal/mattermost"
)

type pardisMattermost struct {
	fakeMM
	verified bool
}

func (m *pardisMattermost) GetUser(_ context.Context, id string) (mattermost.User, error) {
	return mattermost.User{ID: id, Email: m.email, EmailVerified: m.verified}, nil
}

func TestPardisMattermostSession(t *testing.T) {
	mcp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "https://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource": origin + "/mcp", "authorization_servers": []string{origin + "/"},
			})
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": origin, "authorization_endpoint": origin + "/authorize",
				"token_endpoint": origin + "/token", "revocation_endpoint": origin + "/revoke",
				"registration_endpoint": origin + "/register", "code_challenge_methods_supported": []string{"S256"},
			})
		case "/register":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"client_id":"test-client"}`)
		case "/token":
			_, _ = io.WriteString(w, `{"access_token":"test-access","refresh_token":"test-refresh","token_type":"Bearer","expires_in":3600}`)
		case "/revoke":
			if r.PostFormValue("token") != "test-refresh" {
				t.Error("disconnect revoked a different grant")
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mcp.Close)
	ctx := context.Background()
	var verifyErr, answerErr error
	var history string
	verify := func(_ context.Context, token, email string) error {
		if token != "test-access" || email != "alice@example.test" {
			t.Error("verification received the wrong user's grant")
		}
		return verifyErr
	}
	cfg := botoauth.Outgoing{
		Resource: mcp.URL + "/mcp", CallbackURL: "https://bot.example.test/oauth/callback", StoreDir: t.TempDir(),
	}
	transport := mcp.Client().Transport.(*http.Transport)
	links, err := botoauth.NewLinks(ctx, cfg, "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", transport, verify)
	if err != nil {
		t.Fatal(err)
	}
	mm := &pardisMattermost{fakeMM: fakeMM{email: "alice@example.test"}}
	svc := New(mm, &fakeBrain{}, &fakeResolver{}, Options{
		ConversationTTL: time.Hour, RatePerMin: 100, RateBurst: 100,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.SetPardis(&Pardis{
		Links: links, Verify: verify,
		Answer: func(_ context.Context, token, user, query, previous, _ string) (string, error) {
			if token != "test-access" || user != mm.email {
				t.Error("question used the wrong grant")
			}
			history = previous
			return "Protected result for " + query, answerErr
		},
	})
	send := func(channelType, query, want string) string {
		t.Helper()
		p := post()
		p.ChannelType, p.Message = channelType, query
		before := len(mm.posted)
		if err := svc.OnPost(ctx, p); err != nil {
			t.Fatal(err)
		}
		if len(mm.posted) != before+1 || !strings.Contains(mm.posted[before], want) {
			t.Fatalf("wanted reply containing %q, got %v", want, mm.posted[before:])
		}
		return mm.posted[before]
	}
	connect := func() {
		t.Helper()
		const prefix = "Sign in to Pardis with your work account: "
		reply := send("D", "connect pardis", prefix)
		link, err := url.Parse(strings.TrimPrefix(reply, prefix))
		if err != nil || link.Path != "/authorize" {
			t.Fatalf("invalid Pardis sign-in link: %s (%v)", reply, err)
		}
		w := httptest.NewRecorder()
		links.Callback(w, httptest.NewRequest(http.MethodGet, "/oauth/callback?code=test-code&state="+link.Query().Get("state"), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("callback returned %d: %s", w.Code, w.Body)
		}
	}

	send("O", "connect pardis", "Send me a direct message")
	send("D", "connect pardis", "Set and verify your Mattermost work email")
	mm.verified = true
	send("D", "list apps", "to link your account")
	connect()
	send("D", "list apps", "Protected result")
	send("D", "filter results", "Protected result")
	if !strings.Contains(history, "list apps") || strings.Contains(history, "Protected result") {
		t.Fatalf("follow-up included stored tool results: %q", history)
	}

	verifyErr = errors.New("temporary auth outage")
	send("D", "filter results", "Your connection is preserved")
	verifyErr = brain.ErrIdentityMismatch
	send("D", "filter results", "does not match your Mattermost identity")
	verifyErr = nil
	send("D", "filter results", "Protected result")
	answerErr = brain.ErrPardisUnauthorized
	send("D", "filter results", "Pardis rejected your session")
	send("D", "filter results", "to link your account")

	answerErr = nil
	connect()
	send("D", "disconnect pardis", "Pardis disconnected")
	send("D", "list apps", "to link your account")

	// Directory-backed Mattermost may omit email_verified. The directory email
	// remains required and MCP must return that same identity on every call.
	svc.pardis.TrustDirectoryEmail = true
	connect()
	send("D", "disconnect pardis", "Pardis disconnected")
	svc.pardis.TrustDirectoryEmail = false
	mm.verified = false
	send("D", "connect pardis", "Set and verify your Mattermost work email")
}
