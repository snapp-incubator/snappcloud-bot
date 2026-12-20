package bestpractice

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/report"
)

// Everything a person reads about a report is rendered here from templates:
// nothing in it is written by a model.

func counts(fs []Finding) (high, medium int) {
	for _, f := range fs {
		if f.Severity == High {
			high++
		} else {
			medium++
		}
	}
	return high, medium
}

// PreviewRoot is the short post that opens a report's thread in the admin
// channel.
func PreviewRoot(r Report, rt report.Routing, loc *time.Location) string {
	var b strings.Builder
	send := r.Sendable()
	high, _ := counts(send)
	fmt.Fprintf(&b, "**Best-practice report `%s`** — %s\n", r.ID, report.FormatTime(r.Created, loc))
	fmt.Fprintf(&b, "%d findings for %d teams (%d high) in %d emails", len(send), len(r.Teams()), high,
		len(Mailings(rt, send, r.SendableIgnored(), r.Admins)))
	if n := len(r.Findings) - len(send); n > 0 {
		fmt.Fprintf(&b, ", plus %d with no owning team", n)
	}
	if len(r.Ignored) > 0 {
		fmt.Fprintf(&b, " · %d ignored on request", len(r.Ignored))
	}
	fmt.Fprintf(&b, " · %d clusters scanned", len(r.Scanned))
	if len(r.Failed) > 0 {
		fmt.Fprintf(&b, ", **%d failed: %s** (partial report)", len(r.Failed), strings.Join(report.SortedKeys(r.Failed), ", "))
	}
	fmt.Fprintf(&b, "\n`report approve %s` · `report reject %s` · `report preview %s <team>` · expires %s",
		r.ID, r.ID, r.ID, report.FormatTime(r.Expires, loc))
	return b.String()
}

// PreviewDetail is the thread under the root: each email and who receives
// it, each team, what has no owner, what was ignored, and what failed.
func PreviewDetail(r Report, rt report.Routing) string {
	var b strings.Builder
	byTeam := map[string][]Finding{}
	var unowned []Finding
	for _, f := range r.Findings {
		if f.Team == "" {
			unowned = append(unowned, f)
			continue
		}
		byTeam[f.Team] = append(byTeam[f.Team], f)
	}

	if ms := Mailings(rt, r.Sendable(), r.SendableIgnored(), r.Admins); len(ms) > 0 {
		b.WriteString("**Emails**, each with its findings in a PDF")
		if len(rt.Cc) > 0 {
			fmt.Fprintf(&b, "; cc on every one: %s", strings.Join(rt.Cc, ", "))
		}
		b.WriteString("\n\n| email | teams | high | medium | to |\n|---|---|---:|---:|---|\n")
		for _, m := range ms {
			high, medium := counts(m.Findings)
			teams := strings.Join(m.Teams, ", ")
			if m.Name == report.OthersName {
				teams = fmt.Sprintf("%d teams in no group", len(m.Teams))
			}
			fmt.Fprintf(&b, "| %s | %s | %d | %d | %s |\n", m.Name, teams, high, medium, toCell(m))
		}
		b.WriteString("\n")
	}

	if len(byTeam) == 0 {
		b.WriteString("No findings for any team.\n")
	} else {
		b.WriteString("**Per team**\n\n| team | clusters | high | medium |\n|---|---|---:|---:|\n")
		for _, team := range report.SortedKeys(byTeam) {
			fs := byTeam[team]
			high, medium := counts(fs)
			fmt.Fprintf(&b, "| %s%s | %s | %d | %d |\n", team, excludedMark(r, team),
				strings.Join(clustersOf(fs), ", "), high, medium)
		}
	}

	if len(unowned) > 0 {
		b.WriteString("\n**No owning team** (namespace has no `snappcloud.io/team` label; not sent to anyone)\n\n")
		b.WriteString("| cluster | namespace | finding | rule |\n|---|---|---|---|\n")
		for _, f := range unowned {
			fmt.Fprintf(&b, "| %s | %s | %s | `%s` |\n", f.Cluster, f.Namespace, cell(f.Title), f.Rule)
		}
	}

	if len(r.Ignored) > 0 {
		list := make([]Ignore, 0, len(r.Ignored))
		for _, ig := range r.Ignored {
			list = append(list, ig.Ignore)
		}
		b.WriteString("\n**Ignored on request** (also listed in each team's email)\n\n" + IgnoreTable(list))
	}

	if r.Diff.Previous != "" {
		fmt.Fprintf(&b, "\nSince `%s`: +%d new · −%d fixed · %d open for 3+ weeks\n",
			r.Diff.Previous, r.Diff.New, r.Diff.Fixed, r.Diff.OpenLong)
	}

	if len(r.Failed) > 0 {
		b.WriteString("\n**Clusters not scanned** — their findings are missing from this report:\n")
		for _, c := range report.SortedKeys(r.Failed) {
			fmt.Fprintf(&b, "- %s: %s\n", c, report.FirstLine(r.Failed[c], 200))
		}
	}
	return b.String()
}

// IgnoreTable lists ignores in chat: who asked, when and why. A reason is shown
// as code, so a mention in it notifies nobody.
func IgnoreTable(list []Ignore) string {
	list = slices.Clone(list)
	slices.SortFunc(list, func(a, b Ignore) int { return strings.Compare(a.Key(), b.Key()) })
	var b strings.Builder
	b.WriteString("| object | rule | asked by | on | expires | reason |\n|---|---|---|---|---|---|\n")
	for _, i := range list {
		fmt.Fprintf(&b, "| `%s` | `%s` | %s | %s | %s | `%s` |\n", i.Target(), i.Rule, cell(i.By),
			DateOf(i.At), DateOf(i.Expires), i.Reason)
	}
	return b.String()
}

// DateOf renders a date with its year: an ignore outlives the calendar year.
func DateOf(t time.Time) string { return t.Format("2 Jan 2006") }

func excludedMark(r Report, team string) string {
	if contains(r.Excluded, team) {
		return " _(excluded)_"
	}
	return ""
}

// toCell names who an email goes to, and why it may reach fewer people than
// expected.
func toCell(m Mailing) string {
	return report.FormatRecipientsCell(m.Name, m.To, m.Cc, m.NoAdmins)
}

// GroupByTeam splits findings by team, in team order.
func GroupByTeam(fs []Finding) map[string][]Finding {
	out := map[string][]Finding{}
	for _, f := range fs {
		out[f.Team] = append(out[f.Team], f)
	}
	return out
}

// DeliverySummary is posted in the report thread once sending is done.
func DeliverySummary(r Report, loc *time.Location) string {
	return report.FormatDeliverySummary(r.DecidedBy, r.DecidedAt, r.Delivery, loc)
}

// StatusLine summarises a report for `report status`.
func StatusLine(r Report, loc *time.Location) string {
	summary := fmt.Sprintf("%d findings for %d teams.", len(r.Sendable()), len(r.Teams()))
	return report.FormatStatusLine("Report", r.ID, r.Created, r.Status, r.Expires, r.DecidedBy, r.DecidedAt, r.SupersededBy, summary, loc)
}

func clustersOf(fs []Finding) []string {
	seen := map[string]bool{}
	for _, f := range fs {
		seen[f.Cluster] = true
	}
	return report.SortedKeys(seen)
}

// cell keeps text inside one markdown table cell.
func cell(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "|", "\\|")), " ")
}
