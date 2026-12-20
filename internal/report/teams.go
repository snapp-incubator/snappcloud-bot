package report

import (
	"context"
	"sort"
	"strings"
)

// ToolTeams is the openshift-mcp tool that lists Team CRs and their admins.
const ToolTeams = "list_teams"

// Caller runs one MCP tool on one cluster with the bot's own authority. The
// brain implements it; nothing a user or the model sends reaches it.
type Caller interface {
	CallSystemTool(ctx context.Context, cluster, tool string, args map[string]any) (string, error)
}

// Team is one Team CR: who administers it.
type Team struct {
	Team   string   `json:"team"`
	Admins []string `json:"admins"`
}

// MergeTeamAdmins combines Team CR lists across clusters into a sorted,
// deduplicated map from team name to normalized admin email addresses.
func MergeTeamAdmins(clusters ...[]Team) map[string][]string {
	seen := map[string]map[string]bool{}
	for _, teams := range clusters {
		for _, t := range teams {
			if seen[t.Team] == nil {
				seen[t.Team] = map[string]bool{}
			}
			for _, a := range t.Admins {
				if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
					seen[t.Team][a] = true
				}
			}
		}
	}
	out := make(map[string][]string, len(seen))
	for team, admins := range seen {
		list := make([]string, 0, len(admins))
		for a := range admins {
			list = append(list, a)
		}
		sort.Strings(list)
		out[team] = list
	}
	return out
}
