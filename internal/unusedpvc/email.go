package unusedpvc

import (
	"fmt"
	"html"
	"html/template"
	"strings"

	"github.com/snapp-incubator/snappcloud-bot/internal/mail"
)

// The template escapes names and other values from the cluster.
var emailTemplate = template.Must(template.New("unused-pvc-email").Parse(`<!doctype html>
<html><body style="font-family:-apple-system,Segoe UI,Roboto,Helvetica,Arial,sans-serif;font-size:14px;line-height:1.5;color:#1f2328;max-width:720px">
<p>{{.Greeting}}</p>
<p>{{.Intro}}</p>
<p>{{.ActionNotice}}</p>
{{if .Rows}}
<table style="border-collapse:collapse;font-size:14px">
<thead><tr>{{range .Columns}}<th scope="col" style="text-align:left;padding:6px 12px;border-bottom:1px solid #d1d9e0">{{.}}</th>{{end}}</tr></thead>
<tbody>
{{range .Rows}}<tr>{{range .}}<td style="vertical-align:top;padding:6px 12px;border-bottom:1px solid #eaeef2;overflow-wrap:anywhere">{{.}}</td>{{end}}</tr>
{{end}}</tbody>
</table>
{{end}}{{if .ReviewRequest}}<p>{{.ReviewRequest}}</p>{{end}}
<p>Thanks,<br>SnappCloud</p>
</body></html>
`))

// NoticeMessage builds the plain-text and HTML email for one routed PVC group.
func NoticeMessage(teams, to, cc []string, claims []Claim) mail.Message {
	who := strings.Join(teams, ", ")
	if len(teams) > 3 {
		who = fmt.Sprintf("%d teams", len(teams))
	}
	greeting := "Hi teams,"
	if len(teams) == 1 {
		greeting = fmt.Sprintf("Hi %s team,", teams[0])
	} else if len(teams) > 1 && len(teams) <= 3 {
		greeting = fmt.Sprintf("Hi %s teams,", who)
	}
	description := "unused persistent volume claims (PVCs)"
	if len(claims) == 1 {
		description = "unused persistent volume claim (PVC)"
	}
	data := struct {
		Greeting      string
		Intro         string
		ActionNotice  string
		ReviewRequest string
		Columns       [6]string
		Rows          [][6]string
	}{
		Greeting:      greeting,
		Intro:         fmt.Sprintf("We noticed %d %s during our latest storage review and wanted to give you a heads-up in case any of them are still needed.", len(claims), description),
		ActionNotice:  "If you need the data, please take it or attach the PVC to a pod. If a PVC stays in this same state after 2 weeks, we'll remove it.",
		ReviewRequest: "If you have any questions or need a hand, please reach out to the Cloud Service Desk and include the cluster, namespace, and PVC name.",
		Columns:       [6]string{"Cluster", "Team", "Namespace", "PVC", "Reason", "Workload"},
		Rows:          make([][6]string, 0, len(claims)),
	}
	subject := fmt.Sprintf("Unused PVC report for %s", who)

	for _, pvc := range claims {
		reason, workload := claimReason(pvc)
		data.Rows = append(data.Rows, [6]string{pvc.Cluster, pvc.Team, pvc.Namespace, pvc.Name, reason, workload})
	}

	var text strings.Builder
	fmt.Fprintf(&text, "%s\n\n%s\n\n%s\n\n", data.Greeting, data.Intro, data.ActionNotice)
	if len(data.Rows) > 0 {
		text.WriteString(strings.Join(data.Columns[:], " | ") + "\n")
	}
	for _, row := range data.Rows {
		text.WriteString(strings.Join(row[:], " | ") + "\n")
	}
	if len(data.Rows) > 0 {
		text.WriteByte('\n')
	}
	if data.ReviewRequest != "" {
		fmt.Fprintf(&text, "%s\n\n", data.ReviewRequest)
	}
	text.WriteString("Thanks,\nSnappCloud\n")

	var markup strings.Builder
	if err := emailTemplate.Execute(&markup, data); err != nil {
		markup.Reset()
		markup.WriteString("<pre>" + html.EscapeString(text.String()) + "</pre>")
	}
	return mail.Message{
		To:      to,
		Cc:      cc,
		Subject: subject,
		Text:    text.String(),
		HTML:    markup.String(),
	}
}

func claimReason(pvc Claim) (reason, workload string) {
	if len(pvc.ScaledBy) > 0 {
		return "Workload scaled to zero", strings.ReplaceAll(strings.Join(pvc.ScaledBy, ", "), "/", " ")
	}
	return "No workload reference", "—"
}
