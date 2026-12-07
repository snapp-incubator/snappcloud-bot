package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

func TestEnforceDefaultNamespaceArg(t *testing.T) {
	e := NewEnforcer(nil)
	if err := e.Check("get_flows", map[string]any{"namespace": "team-a"}, []string{"team-a"}); err != nil {
		t.Fatalf("authorized call denied: %v", err)
	}
	if err := e.Check("get_flows", map[string]any{"namespace": "team-x"}, []string{"team-a"}); err == nil {
		t.Fatal("unauthorized namespace allowed")
	}
}

func TestEnforceSlashFormat(t *testing.T) {
	e := NewEnforcer(map[string]ToolRule{
		"get_pod": {NamespaceArgs: []string{"pod"}, Format: NSSlash},
	})
	if err := e.Check("get_pod", map[string]any{"pod": "team-a/web-0"}, []string{"team-a"}); err != nil {
		t.Fatalf("authorized slash call denied: %v", err)
	}
	if err := e.Check("get_pod", map[string]any{"pod": "kube-system/x"}, []string{"team-a"}); err == nil {
		t.Fatal("unauthorized slash namespace allowed")
	}
}

func TestEnforceMultipleNamespaces(t *testing.T) {
	e := NewEnforcer(map[string]ToolRule{
		"compare": {NamespaceArgs: []string{"namespaces"}, Format: NSPlain},
	})
	// one of the list is not allowed -> deny whole call
	err := e.Check("compare", map[string]any{"namespaces": []any{"team-a", "team-z"}}, []string{"team-a"})
	if err == nil {
		t.Fatal("call touching an unauthorized namespace was allowed")
	}
}

func TestEnforceNonNamespacedPassesUnlessDefaultDeny(t *testing.T) {
	e := NewEnforcer(nil)
	// no "namespace" arg -> non-namespaced -> allowed
	if err := e.Check("server_status", map[string]any{}, []string{"team-a"}); err != nil {
		t.Fatalf("non-namespaced call denied: %v", err)
	}
	e.DefaultDeny = true
	if err := e.Check("server_status", map[string]any{}, []string{"team-a"}); err == nil {
		t.Fatal("DefaultDeny should deny a tool with no explicit rule")
	}
}

func TestEnforceRequireNamespace(t *testing.T) {
	e := NewEnforcer(map[string]ToolRule{
		"list_all": {NamespaceArgs: []string{"namespace"}, RequireNamespace: true},
	})
	if err := e.Check("list_all", map[string]any{}, []string{"team-a"}); err == nil {
		t.Fatal("RequireNamespace should deny an unscoped call")
	}
}

// --- loop ---

type fakeLLM struct {
	turns []Response // scripted responses, one per Complete call
	seen  []Request
	i     int
}

func (f *fakeLLM) Complete(_ context.Context, req Request) (Response, error) {
	f.seen = append(f.seen, req)
	r := f.turns[f.i]
	f.i++
	return r, nil
}

type fakeMCP struct {
	tools  []string
	called []string
	args   []map[string]any // arguments of each call, as the server received them
	output string
	// selfAuthorized marks this server identity-aware: its tools skip namespace
	// enforcement and their results are returned unfiltered (like argocd-mcp).
	selfAuthorized bool
	// unscoped marks this server's results as shared by every authorized caller.
	unscoped bool
	// schema is advertised with every tool this fake serves.
	schema map[string]any
	// server names the MCP server these tools are said to come from.
	server string
}

func (f *fakeMCP) ListTools(context.Context) ([]Tool, error) {
	ts := make([]Tool, 0, len(f.tools))
	for _, n := range f.tools {
		ts = append(ts, Tool{Name: n, SelfAuthorized: f.selfAuthorized, Unscoped: f.unscoped,
			InputSchema: f.schema, Server: f.server})
	}
	return ts, nil
}
func (f *fakeMCP) CallTool(_ context.Context, name string, args map[string]any) (string, error) {
	f.called = append(f.called, name)
	f.args = append(f.args, args)
	if f.output != "" {
		return f.output, nil
	}
	return "flows: 3 dropped", nil
}

func newAgent(l LLM) *Agent {
	return New(l, NewEnforcer(nil), nil, 6, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestRunExecutesAuthorizedToolThenAnswers(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__get_flows", Args: map[string]any{"namespace": "team-a"}}}},
		{Text: "3 packets dropped in team-a"},
	}}
	mcp := &fakeMCP{tools: []string{"get_flows"}}
	out, err := newAgent(llm).Run(context.Background(), Input{
		Query: "drops?", Clusters: []ClusterTools{{Cluster: "okd4-ts-3", Allowed: []string{"team-a"}, MCP: mcp}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out != "3 packets dropped in team-a" {
		t.Fatalf("answer: %q", out)
	}
	if !reflect.DeepEqual(mcp.called, []string{"get_flows"}) {
		t.Fatalf("tool not executed (real name): %v", mcp.called)
	}
}

func TestRunDeniesUnauthorizedToolAndNeverExecutes(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__get_flows", Args: map[string]any{"namespace": "kube-system"}}}},
		{Text: "I can't access that namespace."},
	}}
	mcp := &fakeMCP{tools: []string{"get_flows"}}
	_, err := newAgent(llm).Run(context.Background(), Input{
		Query: "drops in kube-system?", Clusters: []ClusterTools{{Cluster: "okd4-ts-3", Allowed: []string{"team-a"}, MCP: mcp}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mcp.called) != 0 {
		t.Fatalf("unauthorized tool WAS executed: %v", mcp.called)
	}
	last := llm.seen[len(llm.seen)-1]
	res := last.Messages[len(last.Messages)-1].Results
	if len(res) != 1 || !res[0].IsError {
		t.Fatalf("denial not fed back as error result: %+v", res)
	}
}

func TestRunSelfAuthorizedReturnsUnfilteredWithIdentity(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__argocd_my_projects", Args: map[string]any{}}}},
		{Text: "done"},
	}}
	// Output references a namespace the caller is NOT authorized for; a
	// self-authorized server's tool must be returned UNFILTERED (the server
	// already scoped it to the caller).
	mcp := &fakeMCP{tools: []string{"argocd_my_projects"}, selfAuthorized: true,
		output: `{"projects":[{"project":"other-team","namespace":"other-team","capability":"admin"}]}`}
	ag := newAgent(llm)
	_, err := ag.Run(context.Background(), Input{
		User: "alice@example.com", Query: "which projects can I admin?",
		Clusters: []ClusterTools{{Cluster: "okd4-ts-3", Allowed: []string{"team-a"}, MCP: mcp}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mcp.called) != 1 {
		t.Fatalf("self-authorized tool not executed: %v", mcp.called)
	}
	res := lastResults(llm)
	if len(res) != 1 || res[0].IsError {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !strings.Contains(res[0].Content, "other-team") {
		t.Fatalf("self-authorized result was filtered: %q", res[0].Content)
	}
	if strings.Contains(res[0].Content, "withheld") {
		t.Fatalf("self-authorized result should not be gated: %q", res[0].Content)
	}
}

func TestRunSelfAuthorizedDeniedWithoutIdentity(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__argocd_my_projects", Args: map[string]any{}}}},
		{Text: "ok"},
	}}
	mcp := &fakeMCP{tools: []string{"argocd_my_projects"}, selfAuthorized: true, output: "{}"}
	ag := newAgent(llm)
	_, err := ag.Run(context.Background(), Input{ // no User
		Query:    "which projects can I admin?",
		Clusters: []ClusterTools{{Cluster: "okd4-ts-3", Allowed: []string{"team-a"}, MCP: mcp}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mcp.called) != 0 {
		t.Fatalf("self-authorized tool executed without identity: %v", mcp.called)
	}
	res := lastResults(llm)
	if len(res) != 1 || !res[0].IsError {
		t.Fatalf("expected an error result without identity: %+v", res)
	}
}

// lastResults returns the tool results from the most recent LLM request.
func lastResults(llm *fakeLLM) []ToolResult {
	last := llm.seen[len(llm.seen)-1]
	return last.Messages[len(last.Messages)-1].Results
}

func TestRunMultiClusterRoutesToCorrectCluster(t *testing.T) {
	// Two clusters, each with the same tool name; the model targets ts-3.
	ts2 := &fakeMCP{tools: []string{"get_flows"}}
	ts3 := &fakeMCP{tools: []string{"get_flows"}}
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__get_flows", Args: map[string]any{"namespace": "team-a"}}}},
		{Text: "done"},
	}}
	_, err := newAgent(llm).Run(context.Background(), Input{
		Query: "ts-3 drops",
		Clusters: []ClusterTools{
			{Cluster: "okd4-ts-2", Allowed: []string{"team-a"}, MCP: ts2},
			{Cluster: "okd4-ts-3", Allowed: []string{"team-a"}, MCP: ts3},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ts2.called) != 0 {
		t.Fatalf("wrong cluster called: ts-2 got %v", ts2.called)
	}
	if len(ts3.called) != 1 {
		t.Fatalf("target cluster ts-3 not called: %v", ts3.called)
	}
}

type failingResolver struct{}

func (failingResolver) ResolveIPs(context.Context, string, []string) (map[string][]string, error) {
	return nil, errors.New("resolve endpoint unavailable")
}

// Cluster-admins get infra-tool output raw — even when it contains external IPs
// and the resolver is down (BGP peer data is infrastructure, not tenant data).
func TestClusterAdminGetsInfraToolUnfiltered(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__bgp_peers", Args: map[string]any{"node": "cilium-1"}}}},
		{Text: "done"},
	}}
	mcp := &fakeMCP{tools: []string{"bgp_peers"}}
	mcp.output = `{"peers":[{"peer-address":"10.15.10.10","session-state":"established"}]}`

	enforcer := NewEnforcer(map[string]ToolRule{"bgp_peers": {ClusterAdminOnly: true}})
	ag := New(llm, enforcer, failingResolver{}, 6, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := ag.Run(context.Background(), Input{
		Query:    "bgp?",
		Clusters: []ClusterTools{{Cluster: "okd4-ts-3", Allowed: []string{"argocd"}, ClusterAdmin: true, MCP: mcp}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res := llm.seen[len(llm.seen)-1].Messages[2].Results[0]
	if res.IsError {
		t.Fatalf("admin infra result was withheld: %s", res.Content)
	}
	if !strings.Contains(res.Content, "10.15.10.10") {
		t.Fatalf("raw BGP output lost: %s", res.Content)
	}
}

// Non-admins are denied infra tools outright — the call never executes.
func TestNonAdminDeniedInfraTool(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__bgp_peers", Args: map[string]any{"node": "cilium-1"}}}},
		{Text: "done"},
	}}
	mcp := &fakeMCP{tools: []string{"bgp_peers"}}

	enforcer := NewEnforcer(map[string]ToolRule{"bgp_peers": {ClusterAdminOnly: true}})
	ag := New(llm, enforcer, failingResolver{}, 6, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := ag.Run(context.Background(), Input{
		Query:    "bgp?",
		Clusters: []ClusterTools{{Cluster: "okd4-ts-3", Allowed: []string{"argocd"}, MCP: mcp}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mcp.called) != 0 {
		t.Fatalf("infra tool executed for non-admin: %v", mcp.called)
	}
	res := llm.seen[len(llm.seen)-1].Messages[2].Results[0]
	if !res.IsError || !strings.Contains(res.Content, "cluster-admin") {
		t.Fatalf("expected cluster-admin denial, got: %+v", res)
	}
}

// Non-exempt tools keep the fail-closed behavior when resolution is down.
func TestNormalToolStillWithheldOnResolverFailure(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__get_flows", Args: map[string]any{"namespace": "argocd"}}}},
		{Text: "done"},
	}}
	mcp := &fakeMCP{tools: []string{"get_flows"}}
	mcp.output = `[{"src_ip":"10.0.0.9","bytes":10}]`

	ag := New(llm, NewEnforcer(nil), failingResolver{}, 6, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := ag.Run(context.Background(), Input{
		Query:    "flows?",
		Clusters: []ClusterTools{{Cluster: "okd4-ts-3", Allowed: []string{"argocd"}, MCP: mcp}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res := llm.seen[len(llm.seen)-1].Messages[2].Results[0]
	if !res.IsError {
		t.Fatal("tenant-data tool must stay fail-closed when resolution is unavailable")
	}
}

// An unscoped server (Prometheus, while investigations need cluster-wide
// context) is neither scoped on the way in nor filtered on the way out: a query
// naming another tenant's namespace runs as written, and a result full of other
// tenants' namespaces comes back whole.
func TestRunUnscopedToolIsNeitherPinnedNorFiltered(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__query_prometheus",
			Args: map[string]any{"expr": `sum(rate(container_cpu_usage_seconds_total{namespace="other-team"}[5m]))`}}}},
		{Text: "done"},
	}}
	mcp := &fakeMCP{tools: []string{"query_prometheus"}, unscoped: true,
		output: `{"result":[{"metric":{"namespace":"other-team","pod":"api-1"},"value":[1,"0.7"]}]}`}
	enforcer := NewEnforcer(map[string]ToolRule{"query_prometheus": {PromQLArgs: []string{"expr"}}})
	ag := New(llm, enforcer, failingResolver{}, 6, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := ag.Run(context.Background(), Input{
		Query:    "cpu of other-team?",
		Clusters: []ClusterTools{{Cluster: "okd4-ts-3", Allowed: []string{"team-a"}, MCP: mcp}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mcp.called) != 1 {
		t.Fatalf("unscoped tool not executed: %v", mcp.called)
	}
	if got := mcp.args[0]["expr"]; got != `sum(rate(container_cpu_usage_seconds_total{namespace="other-team"}[5m]))` {
		t.Fatalf("unscoped query was rewritten: %v", got)
	}
	res := lastResults(llm)
	if len(res) != 1 || res[0].IsError {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !strings.Contains(res[0].Content, "other-team") || strings.Contains(res[0].Content, "withheld") {
		t.Fatalf("unscoped result was filtered: %q", res[0].Content)
	}
}

// Unscoped widens what a tenant may see, not who counts as cluster-admin: a
// tool the rules reserve for admins stays reserved on an unscoped server.
func TestRunUnscopedStillHonoursClusterAdminOnly(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__list_prometheus_label_names", Args: map[string]any{}}}},
		{Text: "done"},
	}}
	mcp := &fakeMCP{tools: []string{"list_prometheus_label_names"}, unscoped: true}
	enforcer := NewEnforcer(map[string]ToolRule{"list_prometheus_label_names": {ClusterAdminOnly: true}})
	ag := New(llm, enforcer, failingResolver{}, 6, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := ag.Run(context.Background(), Input{
		Query:    "labels?",
		Clusters: []ClusterTools{{Cluster: "okd4-ts-3", Allowed: []string{"team-a"}, MCP: mcp}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mcp.called) != 0 {
		t.Fatalf("admin-only tool executed for non-admin on unscoped server: %v", mcp.called)
	}
	res := lastResults(llm)
	if len(res) != 1 || !res[0].IsError || !strings.Contains(res[0].Content, "cluster-admin") {
		t.Fatalf("expected cluster-admin denial, got: %+v", res)
	}
}

func TestUnusedPVCAuditRequiresAdminWithoutToolRule(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "unused_pvc_audit", Args: map[string]any{}}}},
		{Text: "done"},
	}}
	mcp := &fakeMCP{tools: []string{"unused_pvc_audit"}, unscoped: true}
	_, err := newAgent(llm).Run(t.Context(), Input{
		Query:    "list unused PVCs across this cluster",
		Clusters: []ClusterTools{{Cluster: "teh1", Allowed: []string{"team-a"}, MCP: mcp}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mcp.called) != 0 {
		t.Fatalf("cluster-wide audit ran for a tenant: %v", mcp.called)
	}
}

// An answer the model had to stop mid-sentence is not an answer. It is
// continued, not posted as-is: the reader of a report that stops in the middle
// of a table has no way to tell anything is missing.
func TestRunContinuesAnAnswerThatHitTheOutputLimit(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Text: "The 413 comes from the listener's max request bytes, which is", Truncated: true},
		{Text: " set to 1 MiB on the private ingress class."},
	}}
	ag := newAgent(llm)
	out, err := ag.Run(context.Background(), Input{
		Query:    "why 413?",
		Clusters: []ClusterTools{{Cluster: "c", Allowed: []string{"team-a"}, MCP: &fakeMCP{tools: []string{"t"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "The 413 comes from the listener's max request bytes, which is set to 1 MiB on the private ingress class."
	if out != want {
		t.Fatalf("answer not continued:\n got %q\nwant %q", out, want)
	}
	if len(llm.seen) != 2 {
		t.Fatalf("expected one continuation request, got %d calls", len(llm.seen))
	}
	last := llm.seen[1].Messages[len(llm.seen[1].Messages)-1]
	if !strings.Contains(last.Text, "Continue it from exactly where it broke off") {
		t.Fatalf("continuation prompt missing: %+v", last)
	}
}

// Out of tool calls, the model must write an answer — not a plan for work it
// can no longer do. A 413 investigation once ended with "let me also confirm
// by looking at the Contour configuration", posted to the user as the answer.
func TestRunAtToolLimitDemandsAnAnswerNotAPlan(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "c__t", Args: map[string]any{}}}},
		{Calls: []ToolCall{{ID: "2", Name: "c__t", Args: map[string]any{}}}},
		{Text: "The listener caps request bodies at 1 MiB.\n\nNot checked: the Contour configuration."},
	}}
	ag := New(llm, NewEnforcer(nil), nil, 2, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	out, err := ag.Run(context.Background(), Input{
		Query:    "why 413?",
		Clusters: []ClusterTools{{Cluster: "c", Allowed: []string{"team-a"}, MCP: &fakeMCP{tools: []string{"t"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Not checked") {
		t.Fatalf("final answer lost: %q", out)
	}
	last := llm.seen[len(llm.seen)-1]
	if len(last.Tools) != 0 {
		t.Fatalf("the final request must carry no tools, got %d", len(last.Tools))
	}
	msg := last.Messages[len(last.Messages)-1]
	for _, want := range []string{"You have NO tools", "Not checked:", "Do not describe your own progress"} {
		if !strings.Contains(msg.Text, want) {
			t.Fatalf("final instruction missing %q: %q", want, msg.Text)
		}
	}
}

// An investigation that stopped at the tool limit must say so in the message:
// it reads exactly like one that finished, and the person who can raise the
// limit is the one reading it.
func TestRunAtToolLimitSaysSoInTheAnswer(t *testing.T) {
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "c__t", Args: map[string]any{}}}},
		{Text: "The listener caps bodies at 1 MiB."},
	}}
	ag := New(llm, NewEnforcer(nil), nil, 1, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	out, err := ag.Run(context.Background(), Input{
		Query:    "why 413?",
		Clusters: []ClusterTools{{Cluster: "c", Allowed: []string{"team-a"}, MCP: &fakeMCP{tools: []string{"t"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Stopped after 1 tool calls") {
		t.Fatalf("answer does not say it was cut short: %q", out)
	}
	if !strings.Contains(out, "1 MiB") {
		t.Fatalf("answer lost: %q", out)
	}
}

// "Unfiltered" is about authorization, not size. An uncapped infrastructure
// dump takes the whole round's budget with it, and the results of every tool
// called beside it are dropped to make room for one blob nobody can read.
func TestClusterAdminResultIsUnfilteredButStillCapped(t *testing.T) {
	big := strings.Repeat("x", 300_000)
	llm := &fakeLLM{turns: []Response{
		{Calls: []ToolCall{{ID: "1", Name: "okd4-ts-3__envoy_config_dump", Args: map[string]any{}}}},
		{Text: "done"},
	}}
	m := &fakeMCP{tools: []string{"envoy_config_dump"}, output: big}
	enforcer := NewEnforcer(map[string]ToolRule{"envoy_config_dump": {ClusterAdminOnly: true}})
	b := DefaultBudgets()
	b.ResultRunes = 1000
	ag := New(llm, enforcer, failingResolver{}, 4, b, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := ag.Run(context.Background(), Input{
		Query:    "dump",
		Clusters: []ClusterTools{{Cluster: "okd4-ts-3", Allowed: []string{"team-a"}, ClusterAdmin: true, MCP: m}},
	}); err != nil {
		t.Fatal(err)
	}
	res := lastResults(llm)
	if len(res) != 1 || res[0].IsError {
		t.Fatalf("admin tool did not run: %+v", res)
	}
	if n := len([]rune(res[0].Content)); n > 1200 {
		t.Fatalf("admin result was not capped: %d runes", n)
	}
	if !strings.Contains(res[0].Content, "truncated") {
		t.Fatalf("a capped result must say so: %q", res[0].Content[:200])
	}
}

// A cluster whose metrics server is down still returns tools, so nothing
// upstream can tell part of it is missing. The model must be told, or it
// reports the cluster as having no metrics at all — which it did, for a whole
// daily report.
type partialMCP struct {
	fakeMCP
	failures []string
}

func (p *partialMCP) ListFailures() []string { return p.failures }

func TestRunTellsTheModelWhenOnlySomeOfAClustersServersAnswered(t *testing.T) {
	llm := &fakeLLM{turns: []Response{{Text: "done"}}}
	m := &partialMCP{failures: []string{"okd4-teh-1-5"}}
	m.tools = []string{"list_pods"}
	ag := New(llm, NewEnforcer(nil), nil, 3, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := ag.Run(context.Background(), Input{
		System: "SYS", Query: "report",
		Clusters: []ClusterTools{{Cluster: "okd4-teh-1", Allowed: []string{"team-a"}, MCP: m}},
	}); err != nil {
		t.Fatal(err)
	}
	sys := llm.seen[0].System
	if !strings.Contains(sys, "okd4-teh-1 (okd4-teh-1-5)") || !strings.Contains(sys, "Part of a cluster is missing") {
		t.Fatalf("a partly-answering cluster was not reported to the model: %q", sys)
	}
}

// End to end: the server inventory reaches the model's system prompt.
func TestRunTellsTheModelWhichServersAnswered(t *testing.T) {
	llm := &fakeLLM{turns: []Response{{Text: "done"}}}
	m := &fakeMCP{tools: []string{"query_prometheus", "list_prometheus_metric_names"}}
	m.server = "cloud-grafana-mcp"
	ag := New(llm, NewEnforcer(nil), nil, 3, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := ag.Run(context.Background(), Input{
		System: "SYS", Query: "report",
		Clusters: []ClusterTools{{Cluster: "okd4-teh-1", Allowed: []string{"team-a"}, MCP: m}},
	}); err != nil {
		t.Fatal(err)
	}
	if sys := llm.seen[0].System; !strings.Contains(sys, "okd4-teh-1 answered with cloud-grafana-mcp (2)") {
		t.Fatalf("server inventory missing from the prompt: %q", sys)
	}
}

// Cluster-admin tools are offered to cluster-admins only: for anyone else they
// would take slots under maxTools and could only ever be denied.
func TestAdminOnlyToolsAreOfferedToAdminsOnly(t *testing.T) {
	enforcer := NewEnforcer(map[string]ToolRule{"bgp_peers": {ClusterAdminOnly: true}})
	offered := func(admin bool) []string {
		llm := &fakeLLM{turns: []Response{{Text: "ok"}}}
		ag := New(llm, enforcer, failingResolver{}, 6, DefaultBudgets(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		_, err := ag.Run(context.Background(), Input{Query: "q", Clusters: []ClusterTools{{
			Cluster: "okd4-ts-3", Allowed: []string{"team-a"}, ClusterAdmin: admin,
			MCP: &fakeMCP{tools: []string{"bgp_peers", "list_pods"}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return names(llm.seen[0].Tools)
	}
	if got := offered(false); len(got) != 1 || got[0] != "list_pods" {
		t.Errorf("non-admin offered %v, want only list_pods", got)
	}
	if got := offered(true); len(got) != 2 {
		t.Errorf("admin offered %v, want both tools", got)
	}
}
