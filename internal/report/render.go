package report

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// FormatTime renders a time in the report timezone, naming the zone.
func FormatTime(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	return t.In(loc).Format("Mon 2 Jan 15:04") + " " + loc.String()
}

// FormatRecipientsCell describes who receives a routed mailing and notes any
// teams lacking admins.
func FormatRecipientsCell(name string, to, cc, noAdmins []string) string {
	var notes []string
	if len(noAdmins) > 0 {
		notes = append(notes, "no admins in the Team CR of "+strings.Join(noAdmins, ", "))
	}
	switch {
	case len(to)+len(cc) == 0:
		return "**nobody**: not sent"
	case len(to) == 0 && name == OthersName:
		return "**cc only** (no recipients configured for teams in no group)"
	case len(to) == 0:
		return "**cc only** (" + strings.Join(notes, "; ") + ")"
	case len(notes) > 0:
		return strings.Join(to, ", ") + " (" + strings.Join(notes, "; ") + ")"
	}
	return strings.Join(to, ", ")
}

// FormatDeliverySummary renders the thread summary posted after report emails
// are sent.
func FormatDeliverySummary(decidedBy string, decidedAt time.Time, d *Delivery, loc *time.Location) string {
	if d == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📬 Approved by %s at %s. Sent **%d** email%s.\n", decidedBy, FormatTime(decidedAt, loc),
		len(d.Sent), plural(len(d.Sent)))
	if d.Interrupted {
		b.WriteString("\n**Sending was interrupted** (timeout or shutdown); the emails not listed as sent did not go out.\n")
	}
	line := func(label string, xs []string) {
		if len(xs) > 0 {
			fmt.Fprintf(&b, "\n- %s: %s", label, strings.Join(xs, " · "))
		}
	}
	line("Sent", d.Sent)
	line("**Not sent**", d.SendFailed)
	line("**Not sent**, nobody to send to", d.Unrouted)
	line("Addresses the mail server refused, or that are not addresses (fix them in the Team CR or the config)", d.Rejected)
	return b.String()
}

// FormatStatusLine formats one report's status line for `report status`.
func FormatStatusLine(label, id string, created time.Time, status Status, expires time.Time, decidedBy string, decidedAt time.Time, supersededBy, summary string, loc *time.Location) string {
	s := fmt.Sprintf("%s `%s` from %s: **%s**", label, id, FormatTime(created, loc), status)
	switch status {
	case StatusPending:
		s += fmt.Sprintf(", waiting for approval until %s", FormatTime(expires, loc))
	case StatusSent, StatusRejected, StatusSending:
		if decidedBy != "" {
			s += fmt.Sprintf(" by %s at %s", decidedBy, FormatTime(decidedAt, loc))
		}
	case StatusExpired:
		if supersededBy != "" {
			s += fmt.Sprintf(", superseded by `%s`", supersededBy)
		}
	}
	return s + ". " + summary
}

// SortedKeys returns m's keys in sorted order.
func SortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// FirstLine returns the first line of s truncated to max runes.
func FirstLine(s string, max int) string {
	if i := strings.IndexByte(s, '\n'); i > 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > max {
		s = string(r[:max-1]) + "…"
	}
	return s
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
