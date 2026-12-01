package botoauth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInternalTransportKeepsOAuthPublicResource(t *testing.T) {
	var host string
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, path = r.Host, r.URL.Path
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(server.Close)
	address := strings.TrimPrefix(server.URL, "http://")
	client := &http.Client{Transport: internalTransport{base: http.DefaultTransport, host: address}}
	// Round-trip verifies local routing; authorization links are not passed through it.
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://mcp.example/.well-known/oauth-authorization-server", nil)
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if host != "mcp.example" || path != "/.well-known/oauth-authorization-server" {
		t.Fatalf("unexpected host/path %q %q", host, path)
	}
}
