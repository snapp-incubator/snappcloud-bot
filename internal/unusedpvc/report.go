// Package unusedpvc collects unused PVC findings, syncs candidate labels,
// and prepares previewed and routed team emails like the best-practice report.
package unusedpvc

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sort"

	"github.com/snapp-incubator/snappcloud-bot/internal/bestpractice"
)

const toolAudit = "unused_pvc_audit"

// Claim is one unused PVC returned by unused_pvc_audit.
type Claim struct {
	Cluster   string   `json:"cluster,omitempty"`
	Namespace string   `json:"namespace"`
	Name      string   `json:"name"`
	Team      string   `json:"team,omitempty"`
	ScaledBy  []string `json:"scaledBy,omitempty"`
}

// Key uniquely identifies a PVC claim across scans.
func (c Claim) Key() string {
	return c.Cluster + "/" + c.Namespace + "/" + c.Name
}

// Inventory is one collection of unused PVCs and team admins across clusters.
type Inventory struct {
	Claims  []Claim
	Unowned []Claim
	Admins  map[string][]string
	Scanned []string
	Failed  map[string]string
}

// SyncLabels syncs candidate deletion labels on every cluster where labels is enabled.
func SyncLabels(ctx context.Context, labels *Labeler, clusters []string, log *slog.Logger) map[string]string {
	errs := map[string]string{}
	for _, cluster := range clusters {
		if !labels.enabled(cluster) {
			continue
		}
		if err := ctx.Err(); err != nil {
			errs[cluster] = err.Error()
			return errs
		}
		result, err := labels.sync(ctx, cluster)
		if err != nil {
			errs[cluster] = err.Error()
			if log != nil {
				log.Warn("unused PVC label update failed", "cluster", cluster, "err", err)
			}
			continue
		}
		if log != nil {
			log.Info("unused PVC label update", "cluster", cluster, "labeled", result.Labeled, "cleared", result.Cleared,
				"failed", result.Failed)
		}
		if result.Failed > 0 {
			errs[cluster] = fmt.Sprintf("%d PVC label updates failed", result.Failed)
		}
	}
	return errs
}

// Collect audits unused PVCs and team admins across clusters.
// A cluster that fails auditing or team lookup is recorded in Failed.
func Collect(ctx context.Context, caller bestpractice.Caller, clusters []string) Inventory {
	inv := Inventory{Failed: map[string]string{}}
	var allTeams [][]bestpractice.Team
	for _, cluster := range clusters {
		if err := ctx.Err(); err != nil {
			inv.Failed[cluster] = err.Error()
			continue
		}
		claims, err := scanClaims(ctx, caller, cluster)
		if err != nil {
			inv.Failed[cluster] = err.Error()
			continue
		}
		var owned, unowned []Claim
		for _, pvc := range claims {
			pvc.Cluster = cluster
			if pvc.Team == "" {
				unowned = append(unowned, pvc)
				continue
			}
			owned = append(owned, pvc)
		}
		if len(owned) > 0 {
			teams, err := fetchTeams(ctx, caller, cluster)
			if err != nil {
				inv.Failed[cluster] = err.Error()
				continue
			}
			allTeams = append(allTeams, teams)
		}
		inv.Scanned = append(inv.Scanned, cluster)
		inv.Claims = append(inv.Claims, owned...)
		inv.Unowned = append(inv.Unowned, unowned...)
	}
	sort.Strings(inv.Scanned)
	sortClaims(inv.Claims)
	sortClaims(inv.Unowned)
	inv.Admins = bestpractice.MergeTeamAdmins(allTeams...)
	return inv
}

// Intersect keeps approved claims that are still unused on re-check.
// Resolved claims are dropped, new claims are held, and claims on clusters
// that could not be re-checked are sent as previewed.
func Intersect(approved, current []Claim, rechecked map[string]bool) (send []Claim, resolved, held, unverified int) {
	cur := make(map[string]Claim, len(current))
	for _, c := range current {
		cur[c.Key()] = c
	}
	seen := make(map[string]bool, len(approved))
	for _, c := range approved {
		seen[c.Key()] = true
		switch live, ok := cur[c.Key()]; {
		case !rechecked[c.Cluster]:
			send = append(send, c)
			unverified++
		case ok:
			send = append(send, live)
		default:
			resolved++
		}
	}
	for k, c := range cur {
		if !seen[k] && rechecked[c.Cluster] {
			held++
		}
	}
	return send, resolved, held, unverified
}

// GroupByTeam splits claims by owning team.
func GroupByTeam(claims []Claim) map[string][]Claim {
	out := map[string][]Claim{}
	for _, c := range claims {
		out[c.Team] = append(out[c.Team], c)
	}
	return out
}

// Mailings routes claims into grouped emails using rt, sorting each email's claims.
func Mailings(rt bestpractice.Routing, claims []Claim, admins map[string][]string) []bestpractice.TeamGroup[Claim] {
	groups := bestpractice.RouteByTeam(rt, GroupByTeam(claims), admins)
	for i := range groups {
		sortClaims(groups[i].Items)
	}
	return groups
}

// MailingOf returns the routed mailing that carries a team's claims.
func MailingOf(groups []bestpractice.TeamGroup[Claim], team string) (bestpractice.TeamGroup[Claim], bool) {
	for _, g := range groups {
		if slices.Contains(g.Teams, team) {
			return g, true
		}
	}
	return bestpractice.TeamGroup[Claim]{}, false
}

func sortClaims(claims []Claim) {
	slices.SortFunc(claims, func(a, b Claim) int {
		return cmp.Or(
			cmp.Compare(a.Team, b.Team),
			cmp.Compare(a.Cluster, b.Cluster),
			cmp.Compare(a.Namespace, b.Namespace),
			cmp.Compare(a.Name, b.Name),
		)
	})
}

func scanClaims(ctx context.Context, caller bestpractice.Caller, cluster string) ([]Claim, error) {
	raw, err := caller.CallSystemTool(ctx, cluster, toolAudit, map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", toolAudit, err)
	}
	var report struct {
		Items []Claim `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		return nil, fmt.Errorf("decode %s: %w", toolAudit, err)
	}
	if report.Items == nil {
		return nil, fmt.Errorf("%s returned no items field", toolAudit)
	}
	for _, pvc := range report.Items {
		if pvc.Namespace == "" || pvc.Name == "" {
			return nil, fmt.Errorf("%s returned a PVC without a namespace or name", toolAudit)
		}
	}
	return report.Items, nil
}

func fetchTeams(ctx context.Context, caller bestpractice.Caller, cluster string) ([]bestpractice.Team, error) {
	raw, err := caller.CallSystemTool(ctx, cluster, bestpractice.ToolTeams, map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", bestpractice.ToolTeams, err)
	}
	var teams struct {
		Teams []bestpractice.Team `json:"teams"`
	}
	if err := json.Unmarshal([]byte(raw), &teams); err != nil {
		return nil, fmt.Errorf("decode %s: %w", bestpractice.ToolTeams, err)
	}
	return teams.Teams, nil
}
