package unusedpvc

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/bestpractice"
)

// PreviewRoot is the short post that opens a PVC report's thread in the admin channel.
func PreviewRoot(r Report, rt bestpractice.Routing, loc *time.Location) string {
	var b strings.Builder
	send := r.Sendable()
	fmt.Fprintf(&b, "**Unused PVC report `%s`** — %s\n", r.ID, bestpractice.FormatTime(r.Created, loc))
	fmt.Fprintf(&b, "%d unused PVCs for %d teams in %d emails", len(send), len(r.Teams()),
		len(Mailings(rt, send, r.Admins)))
	if len(r.Unowned) > 0 {
		fmt.Fprintf(&b, ", plus %d with no owning team", len(r.Unowned))
	}
	fmt.Fprintf(&b, " · %d clusters scanned", len(r.Scanned))
	if len(r.Failed) > 0 {
		fmt.Fprintf(&b, ", **%d failed: %s** (partial report)", len(r.Failed),
			strings.Join(bestpractice.SortedKeys(r.Failed), ", "))
	}
	if len(r.LabelErrors) > 0 {
		fmt.Fprintf(&b, ", **%d label sync failed**", len(r.LabelErrors))
	}
	fmt.Fprintf(&b, "\n`report approve %s` · `report reject %s` · `report preview %s <team>` · expires %s",
		r.ID, r.ID, r.ID, bestpractice.FormatTime(r.Expires, loc))
	return b.String()
}

// PreviewDetail is the thread reply under the preview root: each routed email
// and its recipients, per-team totals, unowned claims, and any errors.
func PreviewDetail(r Report, rt bestpractice.Routing) string {
	var b strings.Builder
	byTeam := GroupByTeam(r.Claims)

	if ms := Mailings(rt, r.Sendable(), r.Admins); len(ms) > 0 {
		b.WriteString("**Emails**")
		if len(rt.Cc) > 0 {
			fmt.Fprintf(&b, "; cc on every one: %s", strings.Join(rt.Cc, ", "))
		}
		b.WriteString("\n\n| email | teams | PVCs | to |\n|---|---|---:|---|\n")
		for _, m := range ms {
			teams := strings.Join(m.Teams, ", ")
			if m.Name == bestpractice.OthersName {
				teams = fmt.Sprintf("%d teams in no group", len(m.Teams))
			}
			to := bestpractice.FormatRecipientsCell(m.Name, m.To, m.Cc, m.NoAdmins)
			fmt.Fprintf(&b, "| %s | %s | %d | %s |\n", m.Name, teams, len(m.Items), to)
		}
		b.WriteString("\n")
	}

	if len(byTeam) == 0 {
		b.WriteString("No unused PVCs for any owning team.\n")
	} else {
		b.WriteString("**Per team**\n\n| team | clusters | PVCs |\n|---|---|---:|\n")
		for _, team := range bestpractice.SortedKeys(byTeam) {
			claims := byTeam[team]
			mark := ""
			if slices.Contains(r.Excluded, team) {
				mark = " _(excluded)_"
			}
			fmt.Fprintf(&b, "| %s%s | %s | %d |\n", team, mark,
				strings.Join(clustersOf(claims), ", "), len(claims))
		}
	}

	if len(r.Unowned) > 0 {
		b.WriteString("\n**No owning team** (not sent to anyone)\n\n")
		b.WriteString("| cluster | namespace | pvc | reason |\n|---|---|---|---|\n")
		for _, c := range r.Unowned {
			reason, _ := claimReason(c)
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", c.Cluster, c.Namespace, c.Name, reason)
		}
	}

	if len(r.LabelErrors) > 0 {
		b.WriteString("\n**Candidate label sync failed**:\n")
		for _, c := range bestpractice.SortedKeys(r.LabelErrors) {
			fmt.Fprintf(&b, "- %s: %s\n", c, bestpractice.FirstLine(r.LabelErrors[c], 200))
		}
	}

	if len(r.Failed) > 0 {
		b.WriteString("\n**Clusters not scanned** — their PVCs are missing from this report:\n")
		for _, c := range bestpractice.SortedKeys(r.Failed) {
			fmt.Fprintf(&b, "- %s: %s\n", c, bestpractice.FirstLine(r.Failed[c], 200))
		}
	}
	return b.String()
}

// DeliverySummary renders the thread summary posted once sending completes.
func DeliverySummary(r Report, loc *time.Location) string {
	return bestpractice.FormatDeliverySummary(r.DecidedBy, r.DecidedAt, r.Delivery, loc)
}

// StatusLine summarises a PVC report for `report status`.
func StatusLine(r Report, loc *time.Location) string {
	summary := fmt.Sprintf("%d unused PVCs for %d teams.", len(r.Sendable()), len(r.Teams()))
	return bestpractice.FormatStatusLine("PVC report", r.ID, r.Created, r.Status, r.Expires, r.DecidedBy, r.DecidedAt, r.SupersededBy, summary, loc)
}

// ClaimsText lists claims in plain text (used when a team is excluded from preview).
func ClaimsText(claims []Claim) string {
	var b strings.Builder
	for _, c := range claims {
		reason, workload := claimReason(c)
		if workload == "—" {
			fmt.Fprintf(&b, "%s / %s / %s — %s\n", c.Cluster, c.Namespace, c.Name, reason)
		} else {
			fmt.Fprintf(&b, "%s / %s / %s — %s (%s)\n", c.Cluster, c.Namespace, c.Name, reason, workload)
		}
	}
	return b.String()
}

func clustersOf(claims []Claim) []string {
	seen := map[string]bool{}
	for _, c := range claims {
		seen[c.Cluster] = true
	}
	return bestpractice.SortedKeys(seen)
}
