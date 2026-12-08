package unusedpvc

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

type labelCall func(string, map[string]any) (string, error)

func (f labelCall) CallTool(_ context.Context, tool string, args map[string]any) (string, error) {
	return f(tool, args)
}

func TestSyncLabelsRunsAcrossEnabledClusters(t *testing.T) {
	calls := make(map[string]int)
	labeler := &Labeler{clients: make(map[string]labelToolClient)}
	for _, cluster := range []string{"teh1", "teh2"} {
		c := cluster
		labeler.clients[c] = labelCall(func(tool string, args map[string]any) (string, error) {
			if tool != "sync_unused_pvc_labels" || len(args) != 0 {
				t.Fatalf("unexpected tool call %s: %+v", tool, args)
			}
			calls[c]++
			if c == "teh2" {
				return `{"labeled":1,"cleared":0,"failed":2}`, nil
			}
			return `{"labeled":2,"cleared":1,"failed":0}`, nil
		})
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	errs := SyncLabels(t.Context(), labeler, []string{"teh1", "teh2", "teh3"}, log)
	if calls["teh1"] != 1 || calls["teh2"] != 1 || calls["teh3"] != 0 {
		t.Fatalf("unexpected sync calls: %v", calls)
	}
	if len(errs) != 1 || !strings.Contains(errs["teh2"], "2 PVC label updates failed") {
		t.Fatalf("unexpected label errors: %v", errs)
	}
	if empty := SyncLabels(t.Context(), nil, []string{"teh1"}, log); len(empty) != 0 {
		t.Fatalf("nil labeler returned errors: %v", empty)
	}
	if !slices.Equal([]int{calls["teh1"], calls["teh2"]}, []int{1, 1}) {
		t.Fatalf("calls changed unexpectedly: %v", calls)
	}
}

func TestNewLabelerAllowsOnlyHTTPSOrLoopbackHTTP(t *testing.T) {
	for _, url := range []string{
		"https://mcp.example.com/storage/mcp", "http://localhost:8080/storage/mcp",
		"http://127.0.0.1:8080/storage/mcp", "http://[::1]:8080/storage/mcp",
	} {
		if _, err := NewLabeler(map[string]string{"teh1": url}, strings.Repeat("a", 32)); err != nil {
			t.Errorf("valid endpoint %q: %v", url, err)
		}
	}
	for _, url := range []string{
		"http://mcp.example.com/storage/mcp", "http://localhost.example.com/storage/mcp",
		"http://localhost@mcp.example.com/storage/mcp",
	} {
		if _, err := NewLabeler(map[string]string{"teh1": url}, strings.Repeat("a", 32)); err == nil {
			t.Errorf("accepted invalid endpoint %q", url)
		}
	}
}
