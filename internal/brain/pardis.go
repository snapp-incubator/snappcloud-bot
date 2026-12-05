package brain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/agent"
	"github.com/snapp-incubator/snappcloud-bot/internal/mcp"
)

var (
	ErrIdentityMismatch   = errors.New("pardis identity mismatch")
	ErrPardisUnauthorized = errors.New("pardis session rejected")
)

// The MCP's identity is authoritative. Mattermost email matching prevents a
// user from linking a second directory account to their chat identity.
func VerifyPardis(ctx context.Context, transport *http.Transport, url, token, email string) error {
	c := mcp.NewDelegated(url, token, transport, time.Minute, "whoami")
	raw, err := c.CallTool(ctx, "whoami", map[string]any{})
	if c.Unauthorized() {
		return ErrPardisUnauthorized
	}
	if err != nil {
		return err
	}
	var user struct{ Email string }
	if err := json.Unmarshal([]byte(raw), &user); err != nil {
		return fmt.Errorf("decode Pardis identity: %w", err)
	}
	if email == "" || !strings.EqualFold(user.Email, email) {
		return ErrIdentityMismatch
	}
	return nil
}

func (b *Brain) AnswerPardis(ctx context.Context, transport *http.Transport, resource, token, user, query, history, reqID string) (string, error) {
	// One MCP session per turn: no credential or server session crosses users.
	client := mcp.NewDelegated(resource, token, transport, 5*time.Minute)
	instructions, err := client.InstructionsContext(ctx)
	if client.Unauthorized() {
		return "", ErrPardisUnauthorized
	}
	if err != nil {
		return "", fmt.Errorf("pardis MCP initialization: %w", err)
	}
	mux := mcp.NewMux(b.log)
	mux.Add("pardis", client)
	prompt := b.persona + "\nUse only the Pardis tools supplied for this user; MCP enforces identity, role and operation access. Use current MCP results for Pardis data. Prior user requests are context only. For actions needing approval, follow the MCP approval workflow and only use approval the user supplies for the current action.\n" + instructions
	if history != "" {
		prompt += "\nPrior user requests:\n" + history
	}
	answer, err := b.agent.Run(ctx, agent.Input{System: prompt, User: user, Query: query, ReqID: reqID,
		Clusters: []agent.ClusterTools{{Cluster: "pardis-cloud", Alias: "pardis", MCP: muxAdapter{mux}, NoEnforce: true}}})
	if client.Unauthorized() {
		return "", ErrPardisUnauthorized
	}
	return answer, err
}
