package bestpractice

import (
	"slices"

	"github.com/snapp-incubator/snappcloud-bot/internal/report"
)

// Mailing is one email of a report.
type Mailing struct {
	// Name labels it in the admin channel: its group's teams, or report.OthersName.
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

// Mailings splits the findings into emails: the groups in configured order,
// then the other teams. A group with neither findings nor ignored findings
// sends nothing: a team whose only finding is ignored still hears about it.
// When a mailing has nobody in To, the Cc receive it alone.
func Mailings(rt report.Routing, fs []Finding, ignored []IgnoredFinding, admins map[string][]string) []Mailing {
	byTeam := GroupByTeam(fs)
	igByTeam := groupIgnored(ignored)
	type teamBucket struct {
		findings []Finding
		ignored  []IgnoredFinding
	}
	buckets := map[string][]teamBucket{}
	for _, t := range append(report.SortedKeys(byTeam), report.SortedKeys(igByTeam)...) {
		if _, ok := buckets[t]; ok {
			continue
		}
		buckets[t] = []teamBucket{{findings: byTeam[t], ignored: igByTeam[t]}}
	}
	groups := report.RouteByTeam(rt, buckets, admins)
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
