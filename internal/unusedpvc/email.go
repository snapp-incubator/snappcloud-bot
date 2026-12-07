package unusedpvc

import (
	"context"
	"fmt"
	"html"
	"html/template"
	"strings"

	"github.com/snapp-incubator/snappcloud-bot/internal/mail"
)

// The template escapes names and other values from the cluster.
var emailTemplate = template.Must(template.New("unused-pvc-email").Parse(`<!doctype html>
<html><body style="font-family:-apple-system,Segoe UI,Roboto,Helvetica,Arial,sans-serif;font-size:14px;line-height:1.5;color:#1f2328;max-width:720px">
<p>Hi {{.Team}} team,</p>
<p>{{.Intro}}</p>
<p><strong>{{.DeletionNotice}}</strong></p>
<table style="border-collapse:collapse;font-size:14px">
<thead><tr>{{range .Columns}}<th scope="col" style="text-align:left;padding:6px 12px;border-bottom:1px solid #d1d9e0">{{.}}</th>{{end}}</tr></thead>
<tbody>
{{range .Rows}}<tr>{{range .}}<td style="vertical-align:top;padding:6px 12px;border-bottom:1px solid #eaeef2;overflow-wrap:anywhere">{{.}}</td>{{end}}</tr>
{{end}}</tbody>
</table>
<p>{{.ReviewRequest}}</p>
<p>SnappCloud</p>
</body></html>
`))

// SendTestEmail sends the report template with sample claims to a single address.
func SendTestEmail(ctx context.Context, smtp sender, to string) error {
	message := noticeMessage("example-cluster", "example", []string{to}, []claim{
		{Namespace: "example-prod", Name: "old-cache"},
		{Namespace: "example-staging", Name: "data-postgres-0", ScaledBy: []string{"StatefulSet/postgres"}},
	})
	message.Subject = "[TEST] " + message.Subject
	rejected, err := smtp.Send(ctx, message)
	if err != nil {
		return err
	}
	if len(rejected) > 0 {
		return fmt.Errorf("SMTP rejected the test email recipient")
	}
	return nil
}

func noticeMessage(cluster, team string, to []string, claims []claim) mail.Message {
	description := "unused persistent volume claims (PVCs)"
	if len(claims) == 1 {
		description = "unused persistent volume claim (PVC)"
	}
	data := struct {
		Team           string
		Intro          string
		DeletionNotice string
		ReviewRequest  string
		Columns        [4]string
		Rows           [][4]string
	}{
		Team:           team,
		Intro:          fmt.Sprintf("The latest storage scan found %d %s in %s.", len(claims), description, cluster),
		DeletionNotice: "The PVCs listed below will be automatically deleted in two weeks.",
		ReviewRequest:  "If you still need a PVC, contact the Cloud Service Desk before then and include the namespace and PVC name.",
		Columns:        [4]string{"Namespace", "PVC", "Reason", "Workload"},
		Rows:           make([][4]string, 0, len(claims)),
	}
	for _, pvc := range claims {
		reason, workload := "No workload reference", "—"
		if len(pvc.ScaledBy) > 0 {
			reason = "Workload scaled to zero"
			workload = strings.ReplaceAll(strings.Join(pvc.ScaledBy, ", "), "/", " ")
		}
		data.Rows = append(data.Rows, [4]string{pvc.Namespace, pvc.Name, reason, workload})
	}

	var text strings.Builder
	fmt.Fprintf(&text, "Hi %s team,\n\n%s\n\n%s\n\n", data.Team, data.Intro, data.DeletionNotice)
	text.WriteString(strings.Join(data.Columns[:], " | ") + "\n")
	for _, row := range data.Rows {
		text.WriteString(strings.Join(row[:], " | ") + "\n")
	}
	fmt.Fprintf(&text, "\n%s\n\nSnappCloud\n", data.ReviewRequest)

	var markup strings.Builder
	if err := emailTemplate.Execute(&markup, data); err != nil {
		markup.Reset()
		markup.WriteString("<pre>" + html.EscapeString(text.String()) + "</pre>")
	}
	return mail.Message{
		To:      to,
		Subject: fmt.Sprintf("[%s] Unused PVC report for %s", cluster, team),
		Text:    text.String(),
		HTML:    markup.String(),
	}
}
