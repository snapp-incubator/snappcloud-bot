package unusedpvc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/mcp"
)

type notifiedClaim struct {
	UID  string `json:"uid"`
	Team string `json:"team"`
}

type labelResult struct {
	Labeled int `json:"labeled"`
	Cleared int `json:"cleared"`
	Skipped int `json:"skipped"`
	Failed  int `json:"failed"`
}

// Labeler sends the notified claim UIDs to configured OpenShift storage endpoints.
type Labeler struct {
	clients map[string]labelToolClient
}

type labelToolClient interface {
	CallTool(context.Context, string, map[string]any) (string, error)
}

const labelTool = "sync_unused_pvc_labels"

// NewLabeler accepts the full HTTPS URL for each enabled cluster.
func NewLabeler(endpoints map[string]string, token string) (*Labeler, error) {
	if len(token) < 32 {
		return nil, fmt.Errorf("the PVC label token must be at least 32 characters")
	}
	clients := make(map[string]labelToolClient, len(endpoints))
	for cluster, endpoint := range endpoints {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return nil, fmt.Errorf("unusedPVCs.labelEndpoints[%q] must be an HTTPS URL", cluster)
		}
		clients[cluster] = mcp.NewBearer(u.String(), token, 5*time.Minute, labelTool)
	}
	return &Labeler{clients: clients}, nil
}

func (l *Labeler) enabled(cluster string) bool {
	return l != nil && l.clients[cluster] != nil
}

func (l *Labeler) sync(ctx context.Context, cluster string, claims []notifiedClaim) (labelResult, error) {
	var result labelResult
	if claims == nil {
		claims = []notifiedClaim{}
	}
	raw, err := l.clients[cluster].CallTool(ctx, labelTool, map[string]any{"claims": claims})
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return labelResult{}, fmt.Errorf("decode PVC label result: %w", err)
	}
	return result, nil
}
