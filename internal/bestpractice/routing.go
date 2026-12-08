package bestpractice

import (
	"fmt"
	netmail "net/mail"
	"slices"
	"strings"
)

// Routing decides who receives which findings. Each group of teams gets one
// email, to the union of its teams' admins; the findings of every team in no
// group go in one email to Others. Cc is on every email.
type Routing struct {
	Groups [][]string
	Others []string
	Cc     []string
}

// Validate rejects a team in two groups, an empty group and a bad address.
func (rt Routing) Validate() error {
	in := map[string]int{}
	for i, g := range rt.Groups {
		if len(g) == 0 {
			return fmt.Errorf("group %d is empty", i+1)
		}
		for _, t := range g {
			if t = strings.TrimSpace(t); t == "" {
				return fmt.Errorf("group %d has an empty team name", i+1)
			}
			if j, ok := in[t]; ok {
				return fmt.Errorf("team %q is in group %d and group %d", t, j+1, i+1)
			}
			in[t] = i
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

// Mailing is one email of a report.
type Mailing struct {
	// Name labels it in the admin channel: its group's teams, or OthersName.
	Name string
	// Teams are the teams it has findings for, sorted.
	Teams    []string
	Findings []Finding
	// Ignored are its teams' findings left out on request, listed so the
	// team's admins know about them.
	Ignored []IgnoredFinding
	To, Cc  []string
	// NoAdmins are the teams in it whose Team CR names no admin.
	NoAdmins []string
}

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
		m := TeamGroup[T]{Name: strings.Join(g, ", "), Cc: slices.Clone(rt.Cc)}
		for _, t := range g {
			grouped[t] = true
			if len(byTeam[t]) == 0 {
				continue
			}
			m.Teams = append(m.Teams, t)
			if len(admins[t]) == 0 {
				m.NoAdmins = append(m.NoAdmins, t)
			}
			for _, a := range admins[t] {
				if !slices.Contains(m.To, a) {
					m.To = append(m.To, a)
				}
			}
		}
		if len(m.Teams) > 0 {
			slices.Sort(m.Teams)
			m.Items = teamItems(byTeam, m.Teams)
			out = append(out, m)
		}
	}
	others := TeamGroup[T]{Name: OthersName, To: slices.Clone(rt.Others), Cc: slices.Clone(rt.Cc)}
	for _, t := range sortedKeys(byTeam) {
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

// Mailings splits the findings into emails: the groups in configured order,
// then the other teams. A group with neither findings nor ignored findings
// sends nothing: a team whose only finding is ignored still hears about it.
// When a mailing has nobody in To, the Cc receive it alone.
func (rt Routing) Mailings(fs []Finding, ignored []IgnoredFinding, admins map[string][]string) []Mailing {
	byTeam := GroupByTeam(fs)
	igByTeam := groupIgnored(ignored)
	type teamBucket struct {
		findings []Finding
		ignored  []IgnoredFinding
	}
	buckets := map[string][]teamBucket{}
	for _, t := range append(sortedKeys(byTeam), sortedKeys(igByTeam)...) {
		if _, ok := buckets[t]; ok {
			continue
		}
		buckets[t] = []teamBucket{{findings: byTeam[t], ignored: igByTeam[t]}}
	}
	groups := RouteByTeam(rt, buckets, admins)
	out := make([]Mailing, 0, len(groups))
	for _, g := range groups {
		m := Mailing{
			Name:     g.Name,
			Teams:    g.Teams,
			To:       g.To,
			Cc:       g.Cc,
			NoAdmins: g.NoAdmins,
		}
		for _, b := range g.Items {
			m.Findings = append(m.Findings, b.findings...)
			m.Ignored = append(m.Ignored, b.ignored...)
		}
		out = append(out, m)
	}
	return out
}

// Recipients reports whether the mailing reaches anyone.
func (m Mailing) Recipients() bool { return len(m.To)+len(m.Cc) > 0 }

// MailingOf returns the mailing that carries a team's findings.
func MailingOf(ms []Mailing, team string) (Mailing, bool) {
	for _, m := range ms {
		if slices.Contains(m.Teams, team) {
			return m, true
		}
	}
	return Mailing{}, false
}

// groupIgnored splits ignored findings by team.
func groupIgnored(ignored []IgnoredFinding) map[string][]IgnoredFinding {
	out := map[string][]IgnoredFinding{}
	for _, ig := range ignored {
		out[ig.Finding.Team] = append(out[ig.Finding.Team], ig)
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
