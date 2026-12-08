// Package mcp is a minimal MCP client over the streamable-http transport
// (JSON-RPC POSTed to a `/mcp` endpoint; responses are JSON or SSE). It supports
// exactly what the agent needs: initialize, tools/list, tools/call.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/identity"
)

const protocolVersion = "2025-03-26"

// Client talks to one MCP server.
type Client struct {
	url            string
	authHeader     string // full Authorization header value ("" = none)
	selfAuthorized bool   // identity-aware server: forward X-Remote-User, tools self-authorize
	delegated      bool
	unscoped       bool // results shared by every authorized user: no scoping, no filtering
	// allow, when non-empty, is the only set of tools this server may expose.
	allow map[string]bool
	http  *http.Client

	mu           sync.Mutex
	sessionID    string
	instructions string
	initDone     bool
	nextID       int
	unauthorized atomic.Bool
}

// New builds a client. authHeader is the full Authorization value ("" = none).
// selfAuthorized forwards the caller as X-Remote-User and trusts the server to scope.
func New(url, authHeader string, selfAuthorized bool, timeout time.Duration, allowTools ...string) *Client {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	var allow map[string]bool
	if len(allowTools) > 0 {
		allow = make(map[string]bool, len(allowTools))
		for _, t := range allowTools {
			if t = strings.TrimSpace(t); t != "" {
				allow[t] = true
			}
		}
	}
	return &Client{url: url, authHeader: authHeader, selfAuthorized: selfAuthorized,
		allow: allow, http: &http.Client{Timeout: timeout}}
}

// A refusal of a request sent without credentials looks like any other 403,
// but needs a different fix (add the key vs rotate the token), so it is typed.
var (
	// ErrNoCredential marks a refusal of a request the bot sent with no
	// Authorization header at all. The server is not the thing to look at.
	ErrNoCredential = errors.New("no credential sent")
	// ErrCredentialRefused marks a refusal of a credential the bot did send.
	ErrCredentialRefused = errors.New("credential refused")
)

// URL is the server's endpoint, for logs: the mux names servers by cluster and
// position, which does not say which server it was.
func (c *Client) URL() string { return c.url }

// InstructionsContext returns MCP-authored workflow guidance from initialization.
func (c *Client) InstructionsContext(ctx context.Context) (string, error) {
	if err := c.ensureInit(ctx); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.instructions, nil
}

// Allowed reports whether a tool may be used. An empty allow-list means every
// tool the server advertises.
func (c *Client) Allowed(name string) bool { return c.allow == nil || c.allow[name] }

// SelfAuthorized reports whether this server is identity-aware: its tools
// authorize the caller from the forwarded identity and their results are trusted
// unfiltered.
func (c *Client) SelfAuthorized() bool { return c.selfAuthorized }

// SetUnscoped marks the server's results as shared by every user authorized on
// the cluster: the agent runs its tools without namespace enforcement or result
// filtering. It returns c so it can be chained onto New.
func (c *Client) SetUnscoped(v bool) *Client { c.unscoped = v; return c }

// Unscoped reports whether the server's results are returned to every
// authorized caller unfiltered. See SetUnscoped.
func (c *Client) Unscoped() bool { return c.unscoped }

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("mcp error %d: %s", e.Code, e.Message) }

// ensureInit performs the initialize handshake once.
func (c *Client) ensureInit(ctx context.Context) error {
	c.mu.Lock()
	done := c.initDone
	c.mu.Unlock()
	if done {
		return nil
	}
	result, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "snappcloud-bot", "version": "1"},
	})
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	// Fire-and-forget the initialized notification (no id, no response expected).
	_ = c.notify(ctx, "notifications/initialized")
	var initialized struct {
		Instructions string `json:"instructions"`
	}
	if c.delegated && len(result) > 0 {
		if err := json.Unmarshal(result, &initialized); err != nil {
			return fmt.Errorf("initialize response: %w", err)
		}
	}
	c.mu.Lock()
	c.instructions = initialized.Instructions
	c.initDone = true
	c.mu.Unlock()
	return nil
}

// Tool is one tool advertised by the server.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// SelfAuthorized is stamped by the Mux from the owning server's config (not
	// sent by the server): true when the tool comes from an identity-aware server
	// whose results are trusted unfiltered. See Client.SelfAuthorized.
	SelfAuthorized bool `json:"-"`
	// Unscoped is stamped by the Mux from the owning server's config: true when
	// the tool's results are shared by every authorized caller, unfiltered. See
	// Client.Unscoped.
	Unscoped bool `json:"-"`
	// Server is the name of the server that advertised the tool, stamped by the
	// Mux. The agent trims a long tool list per server, so that a cluster's
	// last-configured server is not the one that always loses its tools.
	Server string `json:"-"`
}

// ListTools returns the server's tools.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	if err := c.ensureInit(ctx); err != nil {
		return nil, err
	}
	raw, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode tools: %w", err)
	}
	if c.allow == nil {
		return out.Tools, nil
	}
	kept := make([]Tool, 0, len(c.allow))
	for _, t := range out.Tools {
		if c.allow[t.Name] {
			kept = append(kept, t)
		}
	}
	return kept, nil
}

// CallTool invokes a tool and returns its concatenated text content.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (string, error) {
	// Enforced on the call as well as the listing: a model that names a tool it
	// was never offered must not reach it.
	if !c.Allowed(name) {
		return "", fmt.Errorf("tool %q is not enabled on this server", name)
	}
	if err := c.ensureInit(ctx); err != nil {
		return "", err
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", err
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode tool result: %w", err)
	}
	var b strings.Builder
	for _, part := range out.Content {
		if part.Type == "text" {
			b.WriteString(part.Text)
		}
	}
	if out.IsError {
		return "", fmt.Errorf("tool reported error: %s", b.String())
	}
	if c.delegated && b.Len() == 0 && len(out.StructuredContent) > 0 {
		return string(out.StructuredContent), nil
	}
	return b.String(), nil
}

// notify sends a notification (no id, no result).
func (c *Client) notify(ctx context.Context, method string) error {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	req, err := c.newRequest(ctx, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

// call sends a JSON-RPC request and returns its result, handling JSON or SSE.
func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()

	body, _ := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	req, err := c.newRequest(ctx, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("post %s: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		c.mu.Lock()
		c.sessionID = sid
		c.mu.Unlock()
	}
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		err := fmt.Errorf("%s: http %d: %s", method, resp.StatusCode, strings.TrimSpace(string(b)))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			if c.authHeader == "" {
				return nil, fmt.Errorf("%w: %w", ErrNoCredential, err)
			}
			if c.delegated && resp.StatusCode == http.StatusUnauthorized {
				c.unauthorized.Store(true)
			}
			return nil, fmt.Errorf("%w: %w", ErrCredentialRefused, err)
		}
		return nil, err
	}

	rpc, err := decodeResponse(resp, id)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	if rpc.Error != nil {
		return nil, rpc.Error
	}
	return rpc.Result, nil
}

func (c *Client) newRequest(ctx context.Context, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.authHeader != "" {
		req.Header.Set("Authorization", c.authHeader)
	}
	// Forward the caller's identity to identity-aware (self-authorized) servers
	// (e.g. argocd-mcp), which use it to resolve the caller's own access. Set by
	// the agent on ctx; never sourced from a tool argument, so the model cannot
	// spoof it.
	if c.selfAuthorized {
		if u := identity.User(ctx); u != "" {
			req.Header.Set("X-Remote-User", u)
		}
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	return req, nil
}

// maxResponseBytes bounds one tool response: responses are parsed again for
// filtering at several times their size, and several are in flight at once.
var maxResponseBytes int64 = 8 << 20 // 8 MiB; raised by SetMaxResponseBytes

// SetMaxResponseBytes raises the ceiling on one tool response. It exists so the
// limit can follow the container's memory rather than being fixed at build
// time: a bot with 4Gi can afford answers a 256Mi one cannot.
func SetMaxResponseBytes(n int64) {
	if n > 0 {
		maxResponseBytes = n
	}
}

// ErrTooLarge marks a response refused for size. The agent recognises it to
// tell the model which of THAT tool's arguments would narrow it — "narrow the
// query" is not actionable when the caller cannot see which knobs exist.
var ErrTooLarge = errors.New("response too large")

// errTooLarge is returned when a tool's response exceeds maxResponseBytes. It
// reads as instruction rather than failure, because the model can act on it.
func errTooLarge() error {
	return fmt.Errorf("tool response exceeded %d MiB and was refused; narrow the query and call it again: %w",
		maxResponseBytes>>20, ErrTooLarge)
}

// decodeResponse reads either a single JSON response or an SSE stream, returning
// the JSON-RPC response whose id matches.
func decodeResponse(resp *http.Response, id int) (*rpcResponse, error) {
	// Bound the read itself. Truncating afterwards is too late: by then the
	// whole body is resident, which is the thing being guarded against.
	body := &limitedReader{r: resp.Body, left: maxResponseBytes}

	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "text/event-stream") {
		rpc, err := decodeSSE(body, id)
		if body.exceeded {
			return nil, errTooLarge()
		}
		return rpc, err
	}
	var rpc rpcResponse
	if err := json.NewDecoder(body).Decode(&rpc); err != nil {
		if body.exceeded {
			return nil, errTooLarge()
		}
		return nil, fmt.Errorf("decode json: %w", err)
	}
	return &rpc, nil
}

// limitedReader stops after left bytes and remembers that it did, so an
// oversized response is reported as such rather than as a parse error on
// truncated JSON.
type limitedReader struct {
	r        io.Reader
	left     int64
	exceeded bool
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		l.exceeded = true
		return 0, io.EOF
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}

// decodeSSE scans `data:` events for the JSON-RPC response with the given id.
func decodeSSE(r io.Reader, id int) (*rpcResponse, error) {
	sc := bufio.NewScanner(r)
	// A single SSE data line carries the whole JSON-RPC response; verbose tools
	// (BPF map listings) can exceed 8 MiB on large clusters.
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var probe struct {
			ID *int `json:"id"`
		}
		if json.Unmarshal([]byte(payload), &probe) != nil || probe.ID == nil || *probe.ID != id {
			continue // a notification or another message
		}
		var rpc rpcResponse
		if err := json.Unmarshal([]byte(payload), &rpc); err != nil {
			return nil, fmt.Errorf("decode sse json: %w", err)
		}
		return &rpc, nil
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read sse: %w", err)
	}
	return nil, fmt.Errorf("no response for id %d in stream", id)
}

// NewBearer builds an MCP client that keeps its bearer token on the configured endpoint.
func NewBearer(endpoint, token string, timeout time.Duration, tools ...string) *Client {
	c := New(endpoint, "Bearer "+token, false, timeout, tools...)
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// NewDelegated limits a user credential to its configured resource endpoint.
func NewDelegated(resource, token string, transport *http.Transport, timeout time.Duration, tools ...string) *Client {
	c := NewBearer(resource, token, timeout, tools...)
	c.delegated = true
	if transport != nil {
		c.http.Transport = transport
	}
	return c
}

// Unauthorized reports whether MCP rejected the credential with HTTP 401.
func (c *Client) Unauthorized() bool { return c.unauthorized.Load() }
