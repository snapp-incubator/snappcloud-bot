package botoauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIntrospectionBindsResourceAndIdentity(t *testing.T) {
	const resource = "https://bot.example/oauth/mcp"
	valid := map[string]any{"active": true, "aud": []string{resource}, "iss": "https://id.example", "exp": time.Now().Add(time.Minute).Unix(), "token_type": "Bearer", "scope": "profile mcp:tools", "sub": "person", "email": "user@example.test", "email_verified": true}
	for _, test := range []struct {
		key   string
		value any
		valid bool
	}{{"aud", resource, true}, {"aud", []string{resource}, true}, {"aud", "other", false}, {"iss", "other", false}, {"exp", 0, false}, {"active", false, false}, {"sub", "", false}, {"email_verified", false, false}, {"scope", "other", false}, {"token_type", "refresh_token", false}} {
		claims := map[string]any{}
		for k, v := range valid {
			claims[k] = v
		}
		claims[test.key] = test.value
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok || u != "app" || p != "secret" || r.PostFormValue("token") != "opaque" {
				t.Error("incorrect introspection credentials")
			}
			_ = json.NewEncoder(w).Encode(claims)
		}))
		v := Verifier{Incoming{Resource: resource, Issuer: "https://id.example", Scope: "mcp:tools", ClientID: "app", IntrospectionURL: ts.URL}, "secret"}
		email, err := v.Email(context.Background(), "opaque")
		ts.Close()
		if (err == nil) != test.valid || test.valid && email != "user@example.test" {
			t.Fatalf("%s %v: unexpected decision", test.key, test.value)
		}
	}
}
