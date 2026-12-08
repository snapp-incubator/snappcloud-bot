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
<p><strong>{{.DeletionNotice}}</strong></p>
{{if .Rows}}
<table style="border-collapse:collapse;font-size:14px">
<thead><tr>{{range .Columns}}<th scope="col" style="text-align:left;padding:6px 12px;border-bottom:1px solid #d1d9e0">{{.}}</th>{{end}}</tr></thead>
<tbody>
{{range .Rows}}<tr>{{range .}}<td style="vertical-align:top;padding:6px 12px;border-bottom:1px solid #eaeef2;overflow-wrap:anywhere">{{.}}</td>{{end}}</tr>
{{end}}</tbody>
</table>
{{end}}{{if .ReviewRequest}}<p>{{.ReviewRequest}}</p>{{end}}
<p>SnappCloud</p>
</body></html>
`))

func noticeMessage(cluster, team string, to []string, claims []claim) mail.Message {
	description := "unused persistent volume claims (PVCs)"
	if len(claims) == 1 {
		description = "unused persistent volume claim (PVC)"
	}
	data := struct {
		Greeting       string
		Intro          string
		DeletionNotice string
		ReviewRequest  string
		Columns        [4]string
		Rows           [][4]string
	}{
		Greeting:       fmt.Sprintf("Hi %s team,", team),
		Intro:          fmt.Sprintf("The latest storage scan found %d %s in %s.", len(claims), description, cluster),
		DeletionNotice: "The PVCs listed below will be automatically deleted in two weeks.",
		ReviewRequest:  "If you still need a PVC, contact the Cloud Service Desk before then and include the namespace and PVC name.",
		Columns:        [4]string{"Namespace", "PVC", "Reason", "Workload"},
		Rows:           make([][4]string, 0, len(claims)),
	}
	subject := fmt.Sprintf("[%s] Unused PVC report for %s", cluster, team)

	for _, pvc := range claims {
		reason, workload := "No workload reference", "—"
		if len(pvc.ScaledBy) > 0 {
			reason = "Workload scaled to zero"
			workload = strings.ReplaceAll(strings.Join(pvc.ScaledBy, ", "), "/", " ")
		}
		data.Rows = append(data.Rows, [4]string{pvc.Namespace, pvc.Name, reason, workload})
	}

	var text strings.Builder
	fmt.Fprintf(&text, "%s\n\n%s\n\n%s\n\n", data.Greeting, data.Intro, data.DeletionNotice)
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
	text.WriteString("SnappCloud\n")

	var markup strings.Builder
	if err := emailTemplate.Execute(&markup, data); err != nil {
		markup.Reset()
		markup.WriteString("<pre>" + html.EscapeString(text.String()) + "</pre>")
	}
	return mail.Message{
		To:      to,
		Subject: subject,
		Text:    text.String(),
		HTML:    markup.String(),
	}
}
