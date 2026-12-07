package unusedpvc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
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
	endpoints map[string]string
	token     string
	client    *http.Client
}

// NewLabeler accepts the full HTTPS URL for each enabled cluster.
func NewLabeler(endpoints map[string]string, token string) (*Labeler, error) {
	if len(token) < 32 {
		return nil, fmt.Errorf("the PVC label token must be at least 32 characters")
	}
	urls := make(map[string]string, len(endpoints))
	for cluster, endpoint := range endpoints {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return nil, fmt.Errorf("unusedPVCs.labelEndpoints[%q] must be an HTTPS URL", cluster)
		}
		urls[cluster] = u.String()
	}
	return &Labeler{endpoints: urls, token: token, client: &http.Client{
		Timeout: 5 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

func (l *Labeler) enabled(cluster string) bool {
	return l != nil && l.endpoints[cluster] != ""
}

func (l *Labeler) sync(ctx context.Context, cluster string, claims []notifiedClaim) (labelResult, error) {
	var result labelResult
	if claims == nil {
		claims = []notifiedClaim{}
	}
	body, err := json.Marshal(struct {
		Claims []notifiedClaim `json:"claims"`
	}{claims})
	if err != nil {
		return result, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.endpoints[cluster], bytes.NewReader(body))
	if err != nil {
		return result, err
	}
	req.Header.Set("Authorization", "Bearer "+l.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.client.Do(req)
	if err != nil {
		return result, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("PVC label endpoint returned HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		return labelResult{}, fmt.Errorf("decode PVC label result: %w", err)
	}
	return result, nil
}
