package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A server that refuses a request the bot sent with no Authorization header
// answers exactly like one that is down: "http 403" with an empty body. That
// read as an outage of five servers per production region in diagnostics while
// every one of them was healthy, because the env var naming the credential was
// absent from the Secret and os.Getenv returned "".
func TestRefusalDistinguishesAMissingCredentialFromARejectedOne(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Basic good" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
			return
		}
		// Empty body, exactly as the real servers answer.
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	t.Run("no header sent", func(t *testing.T) {
		_, err := New(srv.URL, "", false, time.Minute).ListTools(context.Background())
		if !errors.Is(err, ErrNoCredential) {
			t.Fatalf("want ErrNoCredential, got %v", err)
		}
		if errors.Is(err, ErrCredentialRefused) {
			t.Error("a request with no credential cannot have had one refused")
		}
	})

	t.Run("header sent and rejected", func(t *testing.T) {
		_, err := New(srv.URL, "Basic stale", false, time.Minute).ListTools(context.Background())
		if !errors.Is(err, ErrCredentialRefused) {
			t.Fatalf("want ErrCredentialRefused, got %v", err)
		}
		if errors.Is(err, ErrNoCredential) {
			t.Error("a credential was sent; it was not missing")
		}
	})

	t.Run("accepted", func(t *testing.T) {
		if _, err := New(srv.URL, "Basic good", false, time.Minute).ListTools(context.Background()); err != nil {
			t.Fatalf("a good credential must be accepted: %v", err)
		}
	})
}

// Only 401 and 403 are credential verdicts. A 404 is a route or a server that
// is not there, and must not be reported as a Secret problem.
func TestOtherStatusesAreNotCredentialVerdicts(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusBadGateway, http.StatusServiceUnavailable} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		_, err := New(srv.URL, "", false, time.Minute).ListTools(context.Background())
		if errors.Is(err, ErrNoCredential) || errors.Is(err, ErrCredentialRefused) {
			t.Errorf("http %d classified as a credential problem: %v", code, err)
		}
		srv.Close()
	}
}

func TestDelegatedMCPUsesOneTrustedOrigin(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("delegated MCP followed a redirect")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer opaque-grant" {
			t.Error("delegated MCP request lost its grant")
		}
		var rpc struct {
			Method string
			Params struct{ Name string }
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch rpc.Method {
		case "initialize":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"instructions":"Use current access"}}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			switch rpc.Params.Name {
			case "whoami":
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"structuredContent":{"email":"alice@example.test"}}}`)
			case "denied":
				w.WriteHeader(http.StatusForbidden)
			case "expired":
				w.WriteHeader(http.StatusUnauthorized)
			case "redirect":
				http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			}
		}
	}))
	t.Cleanup(server.Close)

	ctx := context.Background()
	transport := server.Client().Transport.(*http.Transport)
	client := NewDelegated(server.URL, "opaque-grant", transport, time.Second)
	if value, err := client.InstructionsContext(ctx); err != nil || value != "Use current access" {
		t.Fatalf("unexpected MCP instructions: %q, %v", value, err)
	}
	if value, err := client.CallTool(ctx, "whoami", nil); err != nil || value != `{"email":"alice@example.test"}` {
		t.Fatalf("unexpected structured identity: %q, %v", value, err)
	}
	if _, err := client.CallTool(ctx, "denied", nil); !errors.Is(err, ErrCredentialRefused) || client.Unauthorized() {
		t.Fatalf("403 was treated as expired: %v", err)
	}
	if _, err := client.CallTool(ctx, "redirect", nil); err == nil || client.Unauthorized() {
		t.Fatalf("redirect was accepted or invalidated the grant: %v", err)
	}
	if _, err := client.CallTool(ctx, "expired", nil); !errors.Is(err, ErrCredentialRefused) || !client.Unauthorized() {
		t.Fatalf("401 did not record credential rejection: %v", err)
	}
}
