// Package report holds shared routing, lifecycle state, team-admin merging,
// and formatting helpers used by scheduled report packages.
package report

import (
	"fmt"
	netmail "net/mail"
	"slices"
	"strings"
)

// RecipientGroup configures one email group: its teams and any extra To
// addresses added alongside those teams' admins.
type RecipientGroup struct {
	Teams               []string `yaml:"teams"`
	AdditionalReceivers []string `yaml:"additionalReceivers"`
}

// Routing decides who receives which report items. Each group of teams gets
// one email, to the union of its teams' admins plus its AdditionalReceivers;
// the items of every team in no group go in one email to Others. Cc is on
// every email.
type Routing struct {
	Groups []RecipientGroup `yaml:"groups"`
	Others []string         `yaml:"others"`
	Cc     []string         `yaml:"cc"`
}

// Validate rejects a team in two groups, an empty group and a bad address.
func (rt Routing) Validate() error {
	in := map[string]int{}
	for i, g := range rt.Groups {
		if len(g.Teams) == 0 {
			return fmt.Errorf("group %d is empty", i+1)
		}
		for _, t := range g.Teams {
			if t = strings.TrimSpace(t); t == "" {
				return fmt.Errorf("group %d has an empty team name", i+1)
			}
			if j, ok := in[t]; ok {
				return fmt.Errorf("team %q is in group %d and group %d", t, j+1, i+1)
			}
			in[t] = i
		}
		for _, a := range g.AdditionalReceivers {
			if _, err := netmail.ParseAddress(a); err != nil {
				return fmt.Errorf("group %d: %q is not an email address", i+1, a)
			}
		}
	}
	for _, a := range slices.Concat(rt.Others, rt.Cc) {
		if _, err := netmail.ParseAddress(a); err != nil {
			return fmt.Errorf("%q is not an email address", a)
		}
	}
	return nil
}

// OthersName labels the email that carries the teams in no group.
const OthersName = "other teams"

// TeamGroup is one routed email's recipients and grouped items.
type TeamGroup[T any] struct {
	Name     string
	Teams    []string
	Items    []T
	To, Cc   []string
	NoAdmins []string
}

// Recipients reports whether the routed group reaches anyone.
func (g TeamGroup[T]) Recipients() bool { return len(g.To)+len(g.Cc) > 0 }

// RouteByTeam splits per-team items into routed email groups: configured
// groups in order, then one combined group for all remaining teams.
func RouteByTeam[T any](rt Routing, byTeam map[string][]T, admins map[string][]string) []TeamGroup[T] {
	grouped := map[string]bool{}
	var out []TeamGroup[T]
	for _, g := range rt.Groups {
		m := TeamGroup[T]{Name: strings.Join(g.Teams, ", "), Cc: slices.Clone(rt.Cc)}
		for _, t := range g.Teams {
			grouped[t] = true
			if len(byTeam[t]) == 0 {
				continue
			}
			m.Teams = append(m.Teams, t)
			if len(admins[t]) == 0 {
				m.NoAdmins = append(m.NoAdmins, t)
			}
			for _, a := range admins[t] {
				m.To = appendUniqueEmail(m.To, a)
			}
		}
		if len(m.Teams) > 0 {
			for _, a := range g.AdditionalReceivers {
				m.To = appendUniqueEmail(m.To, a)
			}
			slices.Sort(m.Teams)
			m.Items = teamItems(byTeam, m.Teams)
			out = append(out, m)
		}
	}
	others := TeamGroup[T]{Name: OthersName, To: slices.Clone(rt.Others), Cc: slices.Clone(rt.Cc)}
	for _, t := range SortedKeys(byTeam) {
		if !grouped[t] && len(byTeam[t]) > 0 {
			others.Teams = append(others.Teams, t)
		}
	}
	if len(others.Teams) > 0 {
		others.Items = teamItems(byTeam, others.Teams)
		out = append(out, others)
	}
	return out
}

func teamItems[T any](byTeam map[string][]T, teams []string) []T {
	var out []T
	for _, t := range teams {
		out = append(out, byTeam[t]...)
	}
	return out
}

func appendUniqueEmail(dst []string, addr string) []string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return dst
	}
	for _, existing := range dst {
		if strings.EqualFold(existing, addr) {
			return dst
		}
	}
	return append(dst, addr)
}
