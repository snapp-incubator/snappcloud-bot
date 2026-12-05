package botoauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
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

func NewLinks(ctx context.Context, cfg Outgoing, key string, transport *http.Transport, verify func(context.Context, string, string) error) (*Links, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	store, err := openTokenStore(cfg.StoreDir, key)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{Timeout: 15 * time.Second, Transport: transport, CheckRedirect: noRedirect}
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

type oauthMetadata struct{ Authorization, Token, Revocation, Registration string }
type metadataDocument struct {
	Issuer        string   `json:"issuer"`
	Authorization string   `json:"authorization_endpoint"`
	Token         string   `json:"token_endpoint"`
	Revocation    string   `json:"revocation_endpoint"`
	Registration  string   `json:"registration_endpoint"`
	PKCE          []string `json:"code_challenge_methods_supported"`
}

type protectedResource struct {
	Resource string   `json:"resource"`
	Issuers  []string `json:"authorization_servers"`
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func discover(ctx context.Context, httpClient *http.Client, cfg Outgoing) (*oauthMetadata, error) {
	resource, _ := url.Parse(cfg.Resource)
	origin := resource.Scheme + "://" + resource.Host
	var protected protectedResource
	if err := fetchMetadata(ctx, httpClient, origin+"/.well-known/oauth-protected-resource/mcp", &protected); err != nil {
		return nil, err
	}
	if protected.Resource != cfg.Resource || (!slices.Contains(protected.Issuers, origin) && !slices.Contains(protected.Issuers, origin+"/")) {
		return nil, errors.New("MCP OAuth discovery does not match the configured resource and issuer")
	}
	var doc metadataDocument
	if err := fetchMetadata(ctx, httpClient, origin+"/.well-known/oauth-authorization-server", &doc); err != nil {
		return nil, err
	}
	if doc.Issuer != origin && doc.Issuer != origin+"/" {
		return nil, errors.New("MCP OAuth issuer mismatch")
	}
	for _, endpoint := range []struct{ url, path string }{
		{doc.Authorization, "/authorize"},
		{doc.Token, "/token"},
		{doc.Revocation, "/revoke"},
		{doc.Registration, "/register"},
	} {
		if endpoint.url != origin+endpoint.path {
			return nil, errors.New("MCP OAuth endpoint does not match configured resource")
		}
	}
	if !slices.Contains(doc.PKCE, "S256") {
		return nil, errors.New("MCP does not support PKCE S256")
	}
	return &oauthMetadata{Authorization: doc.Authorization, Token: doc.Token, Revocation: doc.Revocation, Registration: doc.Registration}, nil
}

func fetchMetadata(ctx context.Context, httpClient *http.Client, endpoint string, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	response, err := httpClient.Do(request)
	if err != nil || readOAuthResponse(response, out) != nil {
		return ErrTemporary
	}
	return nil
}

func readOAuthResponse(response *http.Response, out any) error {
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return errors.New("MCP OAuth request rejected")
	}
	return json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(out)
}

func (l *Links) registerClient(ctx context.Context, metadata *oauthMetadata) (string, error) {
	const registrationPath = ".oauth-registration"
	var record oauthBinding
	err := l.store.read(registrationPath, "registration", &record)
	if err != nil && !errors.Is(err, ErrUnlinked) {
		return "", err
	}
	if record.ClientID != "" && record.Resource == l.cfg.Resource && record.CallbackURL == l.cfg.CallbackURL {
		return record.ClientID, nil
	}
	body := strings.NewReader(fmt.Sprintf(`{"client_name":"Pardis Mattermost Bot","redirect_uris":[%q],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"],"response_types":["code"],"scope":"mcp:tools"}`, l.cfg.CallbackURL))
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, metadata.Registration, body)
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := l.http.Do(request)
	if err != nil {
		return "", fmt.Errorf("MCP registration: %w", err)
	}
	record.ClientID = ""
	if err := readOAuthResponse(response, &record); err != nil || record.ClientID == "" {
		return "", errors.New("MCP dynamic client registration failed")
	}
	record.Resource = l.cfg.Resource
	record.CallbackURL = l.cfg.CallbackURL
	if err := l.store.write(registrationPath, "registration", record); err != nil {
		return "", err
	}
	return record.ClientID, nil
}

func (l *Links) accountLock(user string) *sync.Mutex {
	h := sha256.Sum256([]byte(user))
	return &l.accounts[int(h[0])%len(l.accounts)]
}

// clearPendingLocked removes superseded and expired login attempts. The caller
// holds pendingMu and the account lock for user.
func (l *Links) clearPendingLocked(user string) {
	now := time.Now()
	for state, attempt := range l.pending {
		if attempt.User == user || !now.Before(attempt.Expires) {
			delete(l.pending, state)
		}
	}
}

func (l *Links) Start(user, email string) string {
	lock := l.accountLock(user)
	lock.Lock()
	defer lock.Unlock()
	state, verifier := randomToken(), oauth2.GenerateVerifier()
	l.pendingMu.Lock()
	l.clearPendingLocked(user)
	l.pending[state] = pending{User: user, Email: email, Verifier: verifier, Expires: time.Now().Add(5 * time.Minute)}
	l.pendingMu.Unlock()
	return l.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("resource", l.cfg.Resource))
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
		http.Error(w, "Login expired or declined. Start again in your bot DM.", http.StatusBadRequest)
		return
	}
	lock := l.accountLock(record.User)
	lock.Lock()
	defer lock.Unlock()
	l.pendingMu.Lock()
	record, exists = l.pending[state]
	delete(l.pending, state)
	l.pendingMu.Unlock()
	if !exists || record.User == "" || record.Email == "" || code == "" || !time.Now().Before(record.Expires) || r.URL.Query().Get("error") != "" {
		http.Error(w, "Login expired or declined. Start again in your bot DM.", http.StatusBadRequest)
		return
	}
	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, l.http)
	token, err := l.oauth.Exchange(ctx, code, oauth2.VerifierOption(record.Verifier), oauth2.SetAuthURLParam("resource", l.cfg.Resource))
	if err != nil || token.RefreshToken == "" || !token.Valid() || token.Expiry.IsZero() {
		http.Error(w, "Could not link this account. Start again in your bot DM.", http.StatusForbidden)
		return
	}
	if err := l.verify(ctx, token.AccessToken, record.Email); err != nil {
		http.Error(w, "Could not verify the Pardis identity. Use your matching work account or retry.", http.StatusForbidden)
		return
	}
	if err := l.store.write(userFileKey(record.User), record.User, storedGrant{Binding: l.binding(), Token: token}); err != nil {
		http.Error(w, "Could not save Pardis session.", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write([]byte("Pardis connected. Return to your bot DM."))
}

func (l *Links) binding() oauthBinding {
	return oauthBinding{ClientID: l.oauth.ClientID, Resource: l.cfg.Resource, CallbackURL: l.cfg.CallbackURL}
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
	if record.Binding != l.binding() || record.Token == nil {
		return "", ErrUnlinked
	}
	if record.Token.Valid() && !record.Token.Expiry.IsZero() {
		return record.Token.AccessToken, nil
	}
	if record.Token.RefreshToken == "" {
		return "", ErrUnlinked
	}
	refreshed, err := l.oauth.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, l.http), record.Token).Token()
	if err != nil {
		var oauthError *oauth2.RetrieveError
		if errors.As(err, &oauthError) && oauthError.ErrorCode == "invalid_grant" && oauthError.Response != nil && oauthError.Response.StatusCode == http.StatusBadRequest {
			if err := l.store.delete(userFileKey(user)); err != nil {
				return "", err
			}
			return "", ErrUnlinked
		}
		return "", ErrTemporary
	}
	if refreshed.RefreshToken == "" || !refreshed.Valid() || refreshed.Expiry.IsZero() {
		return "", ErrTemporary
	}
	record.Token = refreshed
	if err := l.store.write(userFileKey(user), user, record); err != nil {
		return "", err
	}
	return refreshed.AccessToken, nil
}

// Invalidate removes the grant only if it still holds the rejected token.
func (l *Links) Invalidate(user, rejectedToken string) error {
	lock := l.accountLock(user)
	lock.Lock()
	defer lock.Unlock()
	var record storedGrant
	if err := l.store.read(userFileKey(user), user, &record); errors.Is(err, ErrUnlinked) {
		return nil
	} else if err != nil {
		return err
	}
	if record.Binding == l.binding() && record.Token != nil && record.Token.AccessToken == rejectedToken {
		return l.store.delete(userFileKey(user))
	}
	return nil
}

func (l *Links) Disconnect(ctx context.Context, user string) error {
	lock := l.accountLock(user)
	lock.Lock()
	defer lock.Unlock()
	l.pendingMu.Lock()
	l.clearPendingLocked(user)
	l.pendingMu.Unlock()
	var record storedGrant
	if err := l.store.read(userFileKey(user), user, &record); errors.Is(err, ErrUnlinked) {
		return nil
	} else if err != nil {
		return err
	}
	if record.Binding != l.binding() || record.Token == nil {
		return l.store.delete(userFileKey(user))
	}
	token, hint := record.Token.RefreshToken, "refresh_token"
	if token == "" {
		token, hint = record.Token.AccessToken, "access_token"
	}
	form := url.Values{"token": {token}, "token_type_hint": {hint}, "client_id": {record.Binding.ClientID}}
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
