package unusedpvc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/mcp"
)

type labelResult struct {
	Labeled int `json:"labeled"`
	Cleared int `json:"cleared"`
	Failed  int `json:"failed"`
}

// Labeler calls the labeling tool on configured OpenShift storage endpoints.
type Labeler struct {
	clients map[string]labelToolClient
}

type labelToolClient interface {
	CallTool(context.Context, string, map[string]any) (string, error)
}

const labelTool = "sync_unused_pvc_labels"

// NewLabeler uses HTTPS for remote endpoints and permits HTTP on loopback for local testing.
func NewLabeler(endpoints map[string]string, token string) (*Labeler, error) {
	if len(token) < 32 {
		return nil, fmt.Errorf("the PVC label token must be at least 32 characters")
	}
	clients := make(map[string]labelToolClient, len(endpoints))
	for cluster, endpoint := range endpoints {
		u, err := url.Parse(endpoint)
		if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return nil, fmt.Errorf("unusedPVCs.labelEndpoints[%q] must be an HTTPS or loopback HTTP URL", cluster)
		}
		host := u.Hostname()
		loopback := host == "localhost" || net.ParseIP(host).IsLoopback()
		if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
			return nil, fmt.Errorf("unusedPVCs.labelEndpoints[%q] must be an HTTPS or loopback HTTP URL", cluster)
		}
		clients[cluster] = mcp.NewBearer(u.String(), token, 5*time.Minute, labelTool)
	}
	return &Labeler{clients: clients}, nil
}

func (l *Labeler) enabled(cluster string) bool {
	return l != nil && l.clients[cluster] != nil
}

func (l *Labeler) sync(ctx context.Context, cluster string) (labelResult, error) {
	var result labelResult
	raw, err := l.clients[cluster].CallTool(ctx, labelTool, map[string]any{})
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return labelResult{}, fmt.Errorf("decode PVC label result: %w", err)
	}
	return result, nil
}
