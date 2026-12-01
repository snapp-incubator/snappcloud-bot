// Package botoauth implements the optional delegated MCP authentication modes.
package botoauth

import (
	"errors"
	"net/http"
	"net/url"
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
	Resource    string `yaml:"resource"`
	Endpoint    string `yaml:"endpoint"`
	MetadataURL string `yaml:"metadataURL"`
	CallbackURL string `yaml:"callbackURL"`
	StoreDir    string `yaml:"storeDir"`
	CAFile      string `yaml:"caFile"`
}

func metadataOrigin(metadataURL, resource string) bool {
	metadata, err := url.Parse(metadataURL)
	resourceURL, resourceErr := url.Parse(resource)
	return err == nil && resourceErr == nil && (metadata.Scheme != resourceURL.Scheme || metadata.Host != resourceURL.Host)
}

func internalMCPURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "http" && u.Hostname() == "mcp" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && u.EscapedPath() == "/mcp"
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
	if resourceErr != nil || err != nil || !httpsURL(o.Resource) || r.Path != "/mcp" || !httpsURL(o.CallbackURL) || u.Path != "/oauth/callback" || !strings.HasPrefix(o.StoreDir, "/") {
		return errors.New("invalid Pardis OAuth resource, HTTPS callback or absolute storage directory")
	}
	if o.Endpoint != "" && !internalMCPURL(o.Endpoint) {
		return errors.New("pardis endpoint may use only the co-located mcp Compose service at /mcp")
	}
	if o.MetadataURL != "" && !httpsURL(o.MetadataURL) {
		return errors.New("pardis OAuth metadataURL must be HTTPS")
	}
	if o.MetadataURL != "" && metadataOrigin(o.MetadataURL, o.Resource) {
		return errors.New("pardis OAuth metadataURL and resource must share one HTTPS origin")
	}
	if o.CAFile != "" && !filepath.IsAbs(o.CAFile) {
		return errors.New("pardis OAuth caFile must be absolute")
	}
	return nil
}

var client = &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
