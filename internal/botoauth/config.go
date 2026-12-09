// Package botoauth implements the optional delegated MCP authentication modes.
package botoauth

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Incoming struct {
	TrustedAuthorizedParties []string          `yaml:"trustedAuthorizedParties"`
	JWKSURL                  string            `yaml:"jwksURL"`
	Audience                 string            `yaml:"audience"`
	SubjectUsers             map[string]string `yaml:"subjectUsers"`
	Resource                 string            `yaml:"resource"`
	Issuer                   string            `yaml:"issuer"`
	IntrospectionURL         string            `yaml:"introspectionURL"`
	ClientID                 string            `yaml:"clientID"`
	Scope                    string            `yaml:"scope"`
}
type Outgoing struct {
	Resource            string `yaml:"resource"`
	CallbackURL         string `yaml:"callbackURL"`
	StoreDir            string `yaml:"storeDir"`
	CAFile              string `yaml:"caFile"`
	TrustDirectoryEmail bool   `yaml:"trustDirectoryEmail"`
}

// Transport is shared by Pardis OAuth and MCP requests. The configured private
// HTTPS endpoint is reached directly, using the system roots and optional CA.
func (o Outgoing) Transport() (*http.Transport, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if o.CAFile == "" {
		return transport, nil
	}
	pem, err := os.ReadFile(o.CAFile)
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
	return transport, nil
}

func httpsURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}
func (o Incoming) Validate() error {
	u, _ := url.Parse(o.Resource)
	if !httpsURL(o.Resource) || u.Path != "/oauth/mcp" || !httpsURL(o.Issuer) {
		return errors.New("invalid OAuth resource or issuer")
	}
	if o.JWKSURL != "" || o.Audience != "" || o.SubjectUsers != nil || o.TrustedAuthorizedParties != nil {
		if !httpsURL(o.JWKSURL) || (strings.TrimSpace(o.Audience) == "" && len(o.TrustedAuthorizedParties) == 0) || o.IntrospectionURL != "" || o.ClientID != "" || o.Scope != "" {
			return errors.New("platform SSO requires jwksURL and an audience or trusted authorized party and cannot be combined with introspection")
		}
		for _, party := range o.TrustedAuthorizedParties {
			if party == "" || strings.TrimSpace(party) != party {
				return errors.New("invalid trusted authorized party")
			}
		}
		for sub, user := range o.SubjectUsers {
			if strings.TrimSpace(sub) == "" || !clusterUser(user) {
				return errors.New("invalid SSO subject mapping")
			}
		}
		return nil
	}
	if !httpsURL(o.IntrospectionURL) || o.ClientID == "" || len(strings.Fields(o.Scope)) != 1 || strings.ContainsAny(o.Scope, " \\\"\r\n\t") {
		return errors.New("invalid incoming OAuth resource, issuer, introspection URL, client ID or scope")
	}
	return nil
}
func (o Outgoing) Validate() error {
	u, err := url.Parse(o.CallbackURL)
	r, resourceErr := url.Parse(o.Resource)
	if resourceErr != nil || err != nil || !httpsURL(o.Resource) || r.EscapedPath() != "/mcp" || r.ForceQuery || !httpsURL(o.CallbackURL) || u.EscapedPath() != "/oauth/callback" || u.ForceQuery || !filepath.IsAbs(o.StoreDir) {
		return errors.New("invalid Pardis OAuth resource, HTTPS callback or absolute storage directory")
	}
	if o.CAFile != "" && !filepath.IsAbs(o.CAFile) {
		return errors.New("pardis OAuth caFile must be absolute")
	}
	return nil
}

var client = &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
