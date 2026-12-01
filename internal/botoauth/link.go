package botoauth

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

var (
	ErrUnlinked  = errors.New("pardis account needs linking")
	ErrTemporary = errors.New("pardis temporarily unavailable")
)

type pending struct {
	User, Email, Verifier string
	Expires               time.Time
}

type Links struct {
	pendingMu sync.Mutex
	accounts  [64]sync.Mutex
	pending   map[string]pending
	cfg       Outgoing
	oauth     *oauth2.Config
	revokeURL string
	store     *tokenStore
	http      *http.Client
	verify    func(context.Context, string, string) error
}

func NewLinks(ctx context.Context, cfg Outgoing, key string, verify func(context.Context, string, string) error) (*Links, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	store, err := openTokenStore(cfg.StoreDir, key)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, err
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, err
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("no Pardis CA certificates found")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	var oauthTransport http.RoundTripper = transport
	if cfg.Endpoint != "" {
		internal, _ := url.Parse(cfg.Endpoint)
		oauthTransport = internalTransport{base: transport, host: internal.Host}
	}
	httpClient := &http.Client{Timeout: 15 * time.Second, Transport: oauthTransport, CheckRedirect: noRedirect}
	links := &Links{cfg: cfg, pending: map[string]pending{}, store: store, http: httpClient, verify: verify}
	metadata, err := discover(ctx, httpClient, cfg)
	if err != nil {
		return nil, err
	}
	registration, err := links.registerClient(ctx, metadata)
	if err != nil {
		return nil, err
	}
	links.oauth = &oauth2.Config{ClientID: registration, RedirectURL: cfg.CallbackURL,
		Endpoint: oauth2.Endpoint{AuthURL: metadata.Authorization, TokenURL: metadata.Token, AuthStyle: oauth2.AuthStyleInParams}, Scopes: []string{"mcp:tools"}}
	links.revokeURL = metadata.Revocation
	return links, nil
}

type oauthMetadata struct{ Authorization, Token, Revocation string }
type metadataDocument struct {
	Issuer        string   `json:"issuer"`
	Authorization string   `json:"authorization_endpoint"`
	Token         string   `json:"token_endpoint"`
	Revocation    string   `json:"revocation_endpoint"`
	Registration  string   `json:"registration_endpoint"`
	PKCE          []string `json:"code_challenge_methods_supported"`
}

// internalTransport routes only OAuth server traffic through the private
// Compose network. The public HTTPS resource and authorize URL are unchanged.
type internalTransport struct {
	base http.RoundTripper
	host string
}

func (t internalTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	target := *request.URL
	target.Scheme = "http"
	target.Host = t.host
	clone.URL = &target
	return t.base.RoundTrip(clone)
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func oauthMetadataURL(cfg Outgoing) string {
	if cfg.MetadataURL != "" {
		return cfg.MetadataURL
	}
	u, _ := url.Parse(cfg.Resource)
	u.Path = "/.well-known/oauth-authorization-server"
	return u.String()
}

func discover(ctx context.Context, httpClient *http.Client, cfg Outgoing) (*oauthMetadata, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, oauthMetadataURL(cfg), nil)
	if err != nil {
		return nil, err
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, ErrTemporary
	}
	var doc metadataDocument
	if readOAuthResponse(response, &doc) != nil {
		return nil, ErrTemporary
	}
	resource, _ := url.Parse(cfg.Resource)
	for rawEndpoint, expected := range map[string]string{doc.Authorization: "/authorize", doc.Token: "/token", doc.Revocation: "/revoke", doc.Registration: "/register"} {
		u, err := url.Parse(rawEndpoint)
		if err != nil || u.Scheme != resource.Scheme || u.Host != resource.Host || u.Path != expected || u.User != nil || u.RawQuery != "" {
			return nil, errors.New("MCP OAuth endpoint does not match configured resource")
		}
	}
	if doc.Issuer != resource.Scheme+"://"+resource.Host+"/" && doc.Issuer != resource.Scheme+"://"+resource.Host {
		return nil, errors.New("MCP OAuth issuer mismatch")
	}
	if !contains(doc.PKCE, "S256") {
		return nil, errors.New("MCP does not support PKCE S256")
	}
	return &oauthMetadata{Authorization: doc.Authorization, Token: doc.Token, Revocation: doc.Revocation}, nil
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func readOAuthResponse(response *http.Response, out any) error {
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return errors.New("MCP OAuth request rejected")
	}
	return json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(out)
}

func (l *Links) registerClient(ctx context.Context, metadata *oauthMetadata) (string, error) {
	const registrationPath = "/.oauth-registration"
	var record struct {
		ClientID string `json:"client_id"`
	}
	if err := l.store.read(registrationPath, "registration", &record); err == nil && record.ClientID != "" {
		return record.ClientID, nil
	}
	registrationURL, err := url.Parse(metadata.Token)
	if err != nil {
		return "", err
	}
	registrationURL.Path = "/register"
	body := strings.NewReader(fmt.Sprintf(`{"client_name":"Pardis Mattermost Bot","redirect_uris":[%q],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"],"response_types":["code"],"scope":"mcp:tools"}`, l.cfg.CallbackURL))
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, registrationURL.String(), body)
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := l.http.Do(request)
	if err != nil {
		return "", fmt.Errorf("MCP registration: %w", err)
	}
	if readOAuthResponse(response, &record) != nil || record.ClientID == "" {
		return "", errors.New("MCP dynamic client registration failed")
	}
	if err := l.store.write(registrationPath, "registration", record); err != nil {
		return "", err
	}
	return record.ClientID, nil
}

func (l *Links) accountLock(user string) *sync.Mutex {
	h := sha256.Sum256([]byte(user))
	return &l.accounts[int(h[0])%len(l.accounts)]
}

func stateKey(state string) string  { return "login-" + hex.EncodeToString(sha256Sum(state)) }
func sha256Sum(value string) []byte { sum := sha256.Sum256([]byte(value)); return sum[:] }

func (l *Links) Start(ctx context.Context, user, email string) (string, error) {
	lock := l.accountLock(user)
	lock.Lock()
	defer lock.Unlock()
	state, verifier := randomToken(), oauth2.GenerateVerifier()
	record := pending{User: user, Email: email, Verifier: verifier, Expires: time.Now().Add(5 * time.Minute)}
	l.pendingMu.Lock()
	for key, previous := range l.pending {
		if previous.User == user || time.Now().After(previous.Expires) {
			delete(l.pending, key)
			_ = l.store.delete(key)
		}
	}
	l.pending[state] = record
	l.pendingMu.Unlock()
	if err := l.store.write(stateKey(state), state, record); err != nil {
		return "", err
	}
	return l.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("resource", l.cfg.Resource)), nil
}

func (l *Links) Callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	state, code := r.URL.Query().Get("state"), r.URL.Query().Get("code")
	l.pendingMu.Lock()
	record, exists := l.pending[state]
	l.pendingMu.Unlock()
	if !exists {
		if err := l.store.read(stateKey(state), state, &record); err != nil {
			exists = false
		} else {
			exists = true
		}
	}
	if !exists || record.User == "" || record.Email == "" || code == "" || state == "" || time.Now().After(record.Expires) || r.URL.Query().Get("error") != "" {
		http.Error(w, "Login expired or declined. Start again in your bot DM.", http.StatusBadRequest)
		return
	}
	lock := l.accountLock(record.User)
	lock.Lock()
	defer lock.Unlock()
	l.pendingMu.Lock()
	delete(l.pending, state)
	l.pendingMu.Unlock()
	_ = l.store.delete(stateKey(state))
	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, l.http)
	token, err := l.oauth.Exchange(ctx, code, oauth2.VerifierOption(record.Verifier), oauth2.SetAuthURLParam("resource", l.cfg.Resource))
	if err != nil || token.RefreshToken == "" || !token.Valid() || token.Expiry.IsZero() {
		http.Error(w, "Could not link this account. Start again in your bot DM.", http.StatusForbidden)
		return
	}
	if err := l.verify(ctx, token.AccessToken, record.Email); err != nil {
		http.Error(w, "This account does not match your Mattermost identity.", http.StatusForbidden)
		return
	}
	if err := l.store.write(userFileKey(record.User), record.User, storedGrant{ClientID: l.oauth.ClientID, Token: token, Version: randomToken()}); err != nil {
		http.Error(w, "Could not save Pardis session.", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write([]byte("Pardis connected. Return to your bot DM."))
}

func userFileKey(user string) string {
	h := sha256.Sum256([]byte(user))
	return hex.EncodeToString(h[:])
}

func (l *Links) Token(ctx context.Context, user string) (string, error) {
	lock := l.accountLock(user)
	lock.Lock()
	defer lock.Unlock()
	var record storedGrant
	if err := l.store.read(userFileKey(user), user, &record); err != nil {
		return "", err
	}
	if record.Token != nil && record.Token.Valid() {
		return record.Token.AccessToken, nil
	}
	if record.Token == nil || record.Token.RefreshToken == "" || record.ClientID != l.oauth.ClientID {
		return "", ErrUnlinked
	}
	config := *l.oauth
	config.ClientID = record.ClientID
	refreshed, err := config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, l.http), record.Token).Token()
	if err != nil {
		var oauthError *oauth2.RetrieveError
		if errors.As(err, &oauthError) && oauthError.ErrorCode == "invalid_grant" {
			return "", ErrUnlinked
		}
		return "", ErrTemporary
	}
	if refreshed.RefreshToken == "" || !refreshed.Valid() || refreshed.Expiry.IsZero() {
		return "", ErrTemporary
	}
	if err := l.store.write(userFileKey(user), user, storedGrant{ClientID: record.ClientID, Token: refreshed, Version: randomToken()}); err != nil {
		return "", err
	}
	return refreshed.AccessToken, nil
}

func (l *Links) Invalidate(user string) error {
	lock := l.accountLock(user)
	lock.Lock()
	defer lock.Unlock()
	return l.store.delete(userFileKey(user))
}

func (l *Links) Disconnect(ctx context.Context, user string) error {
	lock := l.accountLock(user)
	lock.Lock()
	defer lock.Unlock()
	var record storedGrant
	if err := l.store.read(userFileKey(user), user, &record); errors.Is(err, ErrUnlinked) {
		return nil
	} else if err != nil {
		return err
	}
	if record.Token == nil {
		return ErrTemporary
	}
	token, hint := record.Token.RefreshToken, "refresh_token"
	if token == "" {
		token, hint = record.Token.AccessToken, "access_token"
	}
	form := url.Values{"token": {token}, "token_type_hint": {hint}, "client_id": {record.ClientID}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, l.revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := l.http.Do(request)
	if err != nil {
		return ErrTemporary
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return ErrTemporary
	}
	return l.store.delete(userFileKey(user))
}
