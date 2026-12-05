package brain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/snapp-incubator/snappcloud-bot/internal/agent"
)

type pardisTestRunner struct{}

func (pardisTestRunner) Run(ctx context.Context, in agent.Input) (string, error) {
	if len(in.Clusters) != 1 {
		return "", fmt.Errorf("unexpected cluster count %d", len(in.Clusters))
	}
	m := in.Clusters[0].MCP
	tools, err := m.ListTools(ctx)
	if err != nil {
		return "", err
	}
	if len(tools) != 2 || tools[0].Name != "whoami" {
		return "", fmt.Errorf("unexpected tools %v", tools)
	}
	if !strings.Contains(in.System, "MCP workflow instructions") {
		return "", fmt.Errorf("MCP instructions were not propagated")
	}
	return m.CallTool(ctx, "whoami", map[string]any{})
}

func TestPardisUsesEachCallersGrant(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token != "alice" && token != "bob" {
			t.Error("invalid delegated token")
		}
		var rpc struct {
			Method string
			ID     int
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch rpc.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "session-"+token)
			result = map[string]any{"instructions": "MCP workflow instructions"}
		default:
			if r.Header.Get("Mcp-Session-Id") != "session-"+token {
				t.Error("session crossed accounts")
			}
			switch rpc.Method {
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
				return
			case "tools/list":
				result = map[string]any{"tools": []map[string]string{{"name": "whoami"}, {"name": "write"}}}
			case "tools/call":
				result = map[string]any{"structuredContent": map[string]string{"email": token + "@example.test"}}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	}))
	defer server.Close()
	ctx := context.Background()
	b := Brain{agent: pardisTestRunner{}}
	var callers sync.WaitGroup
	for _, user := range []string{"alice", "bob"} {
		callers.Go(func() {
			email := user + "@example.test"
			if err := VerifyPardis(ctx, nil, server.URL, user, email); err != nil {
				t.Error(err)
			}
			if err := VerifyPardis(ctx, nil, server.URL, user, "other@example.test"); err == nil {
				t.Error("identity mismatch accepted")
			}
			answer, err := b.AnswerPardis(ctx, nil, server.URL, user, email, "identity?", "", "req")
			if err != nil || !strings.Contains(answer, email) {
				t.Errorf("wrong answer for %s: %s %v", user, answer, err)
			}
		})
	}
	callers.Wait()
}

// The agent loop can turn a tool error into a text answer. Authentication
// failure still has to reach the Mattermost session handler.
type pardisAnswerOnError struct{}

func (pardisAnswerOnError) Run(ctx context.Context, in agent.Input) (string, error) {
	client := in.Clusters[0].MCP
	if _, err := client.ListTools(ctx); err != nil {
		return "", err
	}
	_, _ = client.CallTool(ctx, "whoami", nil)
	return "agent answer", nil
}

func TestPardisDistinguishesUnauthorizedAndForbidden(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var rpc struct {
				Method string
				ID     int
			}
			if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
				t.Error(err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch rpc.Method {
			case "initialize":
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{}})
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{"tools": []map[string]string{{"name": "whoami"}}}})
			default:
				w.WriteHeader(status)
			}
		}))
		b := Brain{agent: pardisAnswerOnError{}}
		answer, err := b.AnswerPardis(context.Background(), nil, server.URL, "token", "user", "question", "", "req")
		server.Close()
		if status == http.StatusUnauthorized && (answer != "" || !errors.Is(err, ErrPardisUnauthorized)) {
			t.Fatalf("401 returned %q, %v", answer, err)
		}
		if status == http.StatusForbidden && (answer != "agent answer" || err != nil) {
			t.Fatalf("403 was treated as a rejected session: %q, %v", answer, err)
		}
	}
}
