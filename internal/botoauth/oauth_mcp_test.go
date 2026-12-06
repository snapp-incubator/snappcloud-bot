package botoauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type oauthTestServer struct {
	server        *httptest.Server
	registrations atomic.Int32
	refreshes     atomic.Int32
	revocations   atomic.Int32
	refresh       string
	challenge     string
	failToken     atomic.Bool
	failRevoke    atomic.Bool
}

func newOAuthTestServer(t *testing.T) *oauthTestServer {
	t.Helper()
	m := &oauthTestServer{refresh: "refresh-1"}
	m.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "https://" + r.Host
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
			oauthTestJSON(w, http.StatusOK, map[string]any{
				"resource": base + "/mcp", "authorization_servers": []string{base + "/"},
			})
		case "/.well-known/oauth-authorization-server":
			oauthTestJSON(w, http.StatusOK, map[string]any{
				"issuer": base, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token",
				"revocation_endpoint": base + "/revoke", "registration_endpoint": base + "/register",
				"code_challenge_methods_supported": []string{"S256"},
			})
		case "/register":
			var req struct {
				AuthMethod string   `json:"token_endpoint_auth_method"`
				Scope      string   `json:"scope"`
				Redirects  []string `json:"redirect_uris"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			if req.AuthMethod != "none" || req.Scope != "mcp:tools" || len(req.Redirects) != 1 || req.Redirects[0] != "https://bot.example/oauth/callback" {
				t.Errorf("invalid registration %+v", req)
			}
			m.registrations.Add(1)
			oauthTestJSON(w, http.StatusCreated, map[string]any{"client_id": "mattermost-client"})
		case "/token":
			if m.failToken.Load() {
				oauthTestJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
				return
			}
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			if r.PostForm.Get("client_id") != "mattermost-client" || r.PostForm.Get("client_secret") != "" || r.Header.Get("Authorization") != "" {
				t.Error("public client sent a secret")
			}
			switch r.PostForm.Get("grant_type") {
			case "authorization_code":
				sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
				if base64.RawURLEncoding.EncodeToString(sum[:]) != m.challenge {
					t.Error("invalid PKCE verifier")
				}
				if r.PostForm.Get("redirect_uri") != "https://bot.example/oauth/callback" || r.PostForm.Get("resource") != m.server.URL+"/mcp" {
					t.Error("wrong resource or callback")
				}
			case "refresh_token":
				if r.PostForm.Get("refresh_token") != m.refresh {
					oauthTestJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
					return
				}
				m.refreshes.Add(1)
				m.refresh = fmt.Sprintf("refresh-%d", m.refreshes.Load()+1)
			default:
				t.Error("invalid token grant")
			}
			oauthTestJSON(w, http.StatusOK, map[string]any{"access_token": "opaque-access", "refresh_token": m.refresh, "token_type": "Bearer", "expires_in": 3600})
		case "/revoke":
			if m.failRevoke.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			m.revocations.Add(1)
			if r.PostFormValue("token") != m.refresh || r.PostFormValue("client_id") != "mattermost-client" {
				t.Error("wrong revocation")
			}
		}
	}))
	t.Cleanup(m.server.Close)
	return m
}

func oauthTestJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func oauthTestLinks(t *testing.T, server *oauthTestServer, dir string) *Links {
	t.Helper()
	caFile := filepath.Join(dir, "mcp-test-ca.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.server.Certificate().Raw})
	if err := os.WriteFile(caFile, cert, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Outgoing{Resource: server.server.URL + "/mcp", CallbackURL: "https://bot.example/oauth/callback", StoreDir: dir, CAFile: caFile}
	transport, err := cfg.Transport()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(transport.CloseIdleConnections)
	links, err := NewLinks(context.Background(), cfg, "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", transport, func(_ context.Context, token, email string) error {
		if token == "opaque-access" && email == "alice@example.test" {
			return nil
		}
		return errors.New("identity mismatch")
	})
	if err != nil {
		t.Fatal(err)
	}
	return links
}

func oauthTestCallback(t *testing.T, server *oauthTestServer, links *Links, user string) string {
	t.Helper()
	location := links.Start(user, user+"@example.test")
	u, _ := url.Parse(location)
	q := u.Query()
	if q.Get("resource") != server.server.URL+"/mcp" || q.Get("code_challenge_method") != "S256" || q.Get("scope") != "mcp:tools" {
		t.Fatalf("bad authorization: %s", u.Redacted())
	}
	server.challenge = q.Get("code_challenge")
	state := q.Get("state")
	w := httptest.NewRecorder()
	links.Callback(w, httptest.NewRequest(http.MethodGet, "/oauth/callback?code=single-use&state="+url.QueryEscape(state), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("callback %d: %s", w.Code, w.Body.String())
	}
	return state
}

func TestMCPOAuthLifecycle(t *testing.T) {
	server := newOAuthTestServer(t)
	dir := t.TempDir()
	links := oauthTestLinks(t, server, dir)
	state := oauthTestCallback(t, server, links, "alice")
	replayed := httptest.NewRecorder()
	links.Callback(replayed, httptest.NewRequest(http.MethodGet, "/oauth/callback?code=single-use&state="+state, nil))
	if replayed.Code != http.StatusBadRequest {
		t.Fatal("replayed callback accepted")
	}
	restarted := oauthTestLinks(t, server, dir)
	if server.registrations.Load() != 1 {
		t.Fatal("dynamic client re-registered after restart")
	}
	if token, err := restarted.Token(context.Background(), "alice"); err != nil || token != "opaque-access" {
		t.Fatal(token, err)
	}
	plain, err := os.ReadFile(filepath.Join(dir, userFileKey("alice")))
	if err != nil || strings.Contains(string(plain), "opaque-access") {
		t.Fatal("stored token was plaintext")
	}
	server.failRevoke.Store(true)
	if err := restarted.Disconnect(context.Background(), "alice"); !errors.Is(err, ErrTemporary) {
		t.Fatal("expected a retryable revocation failure", err)
	}
	if token, err := restarted.Token(context.Background(), "alice"); err != nil || token != "opaque-access" {
		t.Fatal("temporary revocation failure discarded the grant", err)
	}
	server.failRevoke.Store(false)
	if err := restarted.Disconnect(context.Background(), "alice"); err != nil {
		t.Fatal(err)
	}
	if server.revocations.Load() != 1 {
		t.Fatal("MCP session was not revoked")
	}
	if err := restarted.Disconnect(context.Background(), "alice"); err != nil {
		t.Fatal(err)
	}
}

func TestMCPIdentityMismatchAndEncryptedBinding(t *testing.T) {
	server := newOAuthTestServer(t)
	links := oauthTestLinks(t, server, t.TempDir())
	// Keep a linked user for the cross-user ciphertext check.
	oauthTestCallback(t, server, links, "alice")
	location := links.Start("bob", "bob@example.test")
	u, _ := url.Parse(location)
	server.challenge = u.Query().Get("code_challenge")
	w := httptest.NewRecorder()
	links.Callback(w, httptest.NewRequest(http.MethodGet, "/oauth/callback?code=single-use&state="+u.Query().Get("state"), nil))
	if w.Code != http.StatusForbidden {
		t.Fatal("identity mismatch accepted")
	}
	data, err := os.ReadFile(filepath.Join(links.cfg.StoreDir, userFileKey("alice")))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(links.cfg.StoreDir, userFileKey("mallory")), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := links.Token(context.Background(), "mallory"); err == nil {
		t.Fatal("credential copied across users")
	}
}

func TestMCPPendingLoginCancellation(t *testing.T) {
	server := newOAuthTestServer(t)
	dir := t.TempDir()
	links := oauthTestLinks(t, server, dir)
	oldLink, _ := url.Parse(links.Start("alice", "alice@example.test"))
	activeLink, _ := url.Parse(links.Start("alice", "alice@example.test"))
	if err := links.Disconnect(context.Background(), "alice"); err != nil {
		t.Fatal(err)
	}
	newLink, _ := url.Parse(links.Start("alice", "alice@example.test"))
	restarted := oauthTestLinks(t, server, dir)
	for _, attempt := range []struct {
		links *Links
		url   *url.URL
	}{
		{links, oldLink},
		{links, activeLink},
		{restarted, newLink},
	} {
		w := httptest.NewRecorder()
		attempt.links.Callback(w, httptest.NewRequest(http.MethodGet, "/oauth/callback?code=single-use&state="+attempt.url.Query().Get("state"), nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("cancelled or restarted pending login returned %d", w.Code)
		}
	}
}

func TestMCPGrantBindingAndInvalidation(t *testing.T) {
	server := newOAuthTestServer(t)
	links := oauthTestLinks(t, server, t.TempDir())
	oauthTestCallback(t, server, links, "alice")
	if err := links.Invalidate("alice", "old-access"); err != nil {
		t.Fatal(err)
	}
	if token, err := links.Token(context.Background(), "alice"); err != nil || token != "opaque-access" {
		t.Fatal("stale 401 discarded the current grant", err)
	}

	var record storedGrant
	if err := links.store.read(userFileKey("alice"), "alice", &record); err != nil {
		t.Fatal(err)
	}
	record.Binding.Resource = "https://other.example.test/mcp"
	if err := links.store.write(userFileKey("alice"), "alice", record); err != nil {
		t.Fatal(err)
	}
	if _, err := links.Token(context.Background(), "alice"); !errors.Is(err, ErrUnlinked) {
		t.Fatal("grant for a different audience was accepted", err)
	}
}

func TestMCPRefreshRotationAndFailure(t *testing.T) {
	server := newOAuthTestServer(t)
	links := oauthTestLinks(t, server, t.TempDir())
	key := userFileKey("alice")
	old := storedGrant{Binding: links.binding(), Token: &oauth2.Token{AccessToken: "expired", RefreshToken: "refresh-1", Expiry: time.Now().Add(-time.Minute)}}
	if err := links.store.write(key, "alice", old); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 2 {
		group.Go(func() {
			if token, err := links.Token(context.Background(), "alice"); err != nil || token != "opaque-access" {
				t.Error(token, err)
			}
		})
	}
	group.Wait()
	var record storedGrant
	if err := links.store.read(key, "alice", &record); err != nil {
		t.Fatal(err)
	}
	if record.Token.RefreshToken != "refresh-2" {
		t.Fatal("rotation not persisted")
	}
	server.failToken.Store(true)
	record.Token.Expiry = time.Now().Add(-time.Minute)
	if err := links.store.write(key, "alice", record); err != nil {
		t.Fatal(err)
	}
	if _, err := links.Token(context.Background(), "alice"); !errors.Is(err, ErrTemporary) {
		t.Fatalf("temporary refresh failed incorrectly: %v", err)
	}
	var persisted storedGrant
	if err := links.store.read(key, "alice", &persisted); err != nil || persisted.Token.RefreshToken != server.refresh {
		t.Fatal("transient refresh removed stored grant")
	}
	server.failToken.Store(false)
	persisted.Token.RefreshToken = "revoked"
	if err := links.store.write(key, "alice", persisted); err != nil {
		t.Fatal(err)
	}
	if _, err := links.Token(context.Background(), "alice"); !errors.Is(err, ErrUnlinked) {
		t.Fatalf("revoked refresh grant was not cleared: %v", err)
	}
	if err := links.store.read(key, "alice", &persisted); !errors.Is(err, ErrUnlinked) {
		t.Fatal("terminal OAuth rejection left the grant on disk", err)
	}

}

func TestMCPRejectsMismatchedOAuthDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, change, want string
	}{
		{"resource", "resource", "does not match the configured resource"},
		{"issuer", "issuer", "issuer mismatch"},
		{"authorization collides with token endpoint", "authorization_endpoint", "endpoint does not match"},
		{"PKCE S256 unavailable", "code_challenge_methods_supported", "does not support PKCE S256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				origin := "https://" + r.Host
				switch r.URL.Path {
				case "/.well-known/oauth-protected-resource/mcp":
					resource := origin + "/mcp"
					if tc.change == "resource" {
						resource = origin + "/different"
					}
					oauthTestJSON(w, http.StatusOK, map[string]any{"resource": resource, "authorization_servers": []string{origin}})
				case "/.well-known/oauth-authorization-server":
					doc := map[string]any{
						"issuer": origin, "authorization_endpoint": origin + "/authorize", "token_endpoint": origin + "/token",
						"revocation_endpoint": origin + "/revoke", "registration_endpoint": origin + "/register",
						"code_challenge_methods_supported": []string{"S256"},
					}
					switch tc.change {
					case "issuer":
						doc[tc.change] = "https://different.example.test"
					case "authorization_endpoint":
						doc[tc.change] = doc["token_endpoint"]
					case "code_challenge_methods_supported":
						doc[tc.change] = []string{"plain"}
					}
					oauthTestJSON(w, http.StatusOK, doc)
				default:
					t.Error("client used mismatched metadata")
				}
			}))
			t.Cleanup(server.Close)
			_, err := discover(context.Background(), server.Client(), Outgoing{Resource: server.URL + "/mcp"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("discovery error: %v", err)
			}
		})
	}
}

func TestPardisOutgoingValidatesCredentialDestinations(t *testing.T) {
	cfg := Outgoing{
		Resource: "https://mcp.example.test/mcp", CallbackURL: "https://bot.example.test/oauth/callback",
		StoreDir: t.TempDir(),
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cases := []Outgoing{
		{Resource: "http://mcp.example.test/mcp", CallbackURL: cfg.CallbackURL, StoreDir: cfg.StoreDir},
		{Resource: cfg.Resource, CallbackURL: cfg.CallbackURL + "?code=old", StoreDir: cfg.StoreDir},
		{Resource: cfg.Resource, CallbackURL: cfg.CallbackURL, StoreDir: "relative-store"},
		{Resource: cfg.Resource, CallbackURL: cfg.CallbackURL, StoreDir: cfg.StoreDir, CAFile: "relative-ca"},
	}
	for i, invalid := range cases {
		if err := invalid.Validate(); err == nil {
			t.Errorf("unsafe OAuth configuration %d accepted", i)
		}
	}
	transport, err := cfg.Transport()
	if err != nil {
		t.Fatal(err)
	}
	transport.CloseIdleConnections()
	if transport.Proxy != nil {
		t.Error("Pardis transport must reach the private origin directly")
	}
	cfg.CAFile = filepath.Join(cfg.StoreDir, "missing-ca.pem")
	if _, err := cfg.Transport(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing CA was ignored: %v", err)
	}
	if err := os.WriteFile(cfg.CAFile, []byte("not a certificate"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Transport(); err == nil {
		t.Fatal("malformed CA was ignored")
	}
}
