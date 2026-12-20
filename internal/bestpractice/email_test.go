package bestpractice

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/report"
)

func init() { pdfCompress = false }

var day = time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)

func teamFinding(team, rule string, sev Severity) Finding {
	return Finding{Rule: rule, Severity: sev, Cluster: "teh-1", Namespace: team + "-prod", Team: team,
		Title: "PDB `api` allows no evictions", Detail: "d", Fix: "Set `maxUnavailable: 1`."}
}

func TestMailingsGroupTeamsAndSendTheRestToOthers(t *testing.T) {
	rt := report.Routing{
		Groups: []report.RecipientGroup{
			{Teams: []string{"box", "box-ai"}, AdditionalReceivers: []string{"B@snapp.cab", "extra@example.com"}},
			{Teams: []string{"pay"}},
			{Teams: []string{"quiet"}, AdditionalReceivers: []string{"quiet@example.com"}},
		},
		Others: []string{"tech-ems@snapp.cab"},
		Cc:     []string{"cto@snapp.cab"},
	}
	fs := []Finding{
		teamFinding("pay", RuleQuorumNoPDB, High),
		teamFinding("box-ai", RuleQuorumNoPDB, Medium),
		teamFinding("box", RuleQuorumNoPDB, High),
		teamFinding("ride", RuleQuorumNoPDB, High),
		teamFinding("food", RuleQuorumNoPDB, Medium),
	}
	admins := map[string][]string{
		"box": {"a@snapp.cab", "b@snapp.cab"}, "box-ai": {"b@snapp.cab", "c@snapp.cab"}, "ride": {"r@snapp.cab"},
	}
	ms := Mailings(rt, fs, nil, admins)
	if len(ms) != 3 {
		t.Fatalf("mailings = %+v", ms)
	}
	box, pay, others := ms[0], ms[1], ms[2]
	if box.Name != "box, box-ai" || !slices.Equal(box.Teams, []string{"box", "box-ai"}) ||
		!slices.Equal(box.To, []string{"a@snapp.cab", "b@snapp.cab", "c@snapp.cab", "extra@example.com"}) || len(box.Findings) != 2 {
		t.Errorf("box = %+v", box)
	}
	// pay's Team CR names no admin: the cc receive it alone, and the preview says why.
	if len(pay.To) != 0 || !slices.Equal(pay.NoAdmins, []string{"pay"}) || !pay.Recipients() {
		t.Errorf("pay = %+v", pay)
	}
	// Teams in no group go to Others, whatever their own admins.
	if others.Name != report.OthersName || !slices.Equal(others.Teams, []string{"food", "ride"}) ||
		!slices.Equal(others.To, rt.Others) || !slices.Equal(others.Cc, rt.Cc) {
		t.Errorf("others = %+v", others)
	}
	if m, ok := MailingOf(ms, "ride"); !ok || m.Name != report.OthersName {
		t.Errorf("MailingOf(ride) = %+v", m)
	}
}

func TestRoutingAdditionalReceiversWithoutTeamAdmins(t *testing.T) {
	rt := report.Routing{
		Groups: []report.RecipientGroup{
			{Teams: []string{"pay"}, AdditionalReceivers: []string{"lead@example.com"}},
		},
	}
	ms := Mailings(rt, []Finding{teamFinding("pay", RuleQuorumNoPDB, High)}, nil, nil)
	if len(ms) != 1 || !slices.Equal(ms[0].To, []string{"lead@example.com"}) ||
		!slices.Equal(ms[0].NoAdmins, []string{"pay"}) || !ms[0].Recipients() {
		t.Fatalf("mailings = %+v", ms)
	}
}

// Team names come from cluster objects. The HTML part must escape them.
func TestReportEmailEscapesHTML(t *testing.T) {
	m := Mailing{Name: "x", Teams: []string{"pay<x>"}, Findings: []Finding{teamFinding("pay<x>", RuleMaxUnavailableZero, High)}}
	e, err := ReportEmail(m, nil, nil, false, day, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(e.HTML, "pay<x>") || !strings.Contains(e.HTML, "pay&lt;x&gt;") {
		t.Fatalf("unescaped HTML:\n%s", e.HTML)
	}
	if e.Subject != "SnappCloud best-practice check: 1 finding for pay<x> (1 high)" {
		t.Errorf("subject = %q", e.Subject)
	}
	if e.FileName != "snappcloud-best-practice-2026-10-24.pdf" || strings.Contains(e.Text, "Reply to this email") {
		t.Errorf("file = %q, text:\n%s", e.FileName, e.Text)
	}
}

func TestReportEmailSubjectCountsManyTeams(t *testing.T) {
	m := Mailing{Teams: []string{"a", "b", "c", "d"}}
	for _, team := range m.Teams {
		m.Findings = append(m.Findings, teamFinding(team, RuleQuorumNoPDB, Medium))
	}
	e, err := ReportEmail(m, nil, nil, true, day, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if e.Subject != "SnappCloud best-practice check: 4 findings for 4 teams" || !strings.Contains(e.Text, "Reply to this email") {
		t.Errorf("subject = %q, text:\n%s", e.Subject, e.Text)
	}
}

// The PDF holds every finding with its fix, docs link, and how to exclude it.
func TestReportPDFHoldsEveryFinding(t *testing.T) {
	m := Mailing{Teams: []string{"box", "pay"}, Findings: []Finding{
		teamFinding("box", RuleMinAvailableAll, High), teamFinding("pay", RuleQuorumNoPDB, Medium),
	}}
	m.Findings[1].Kind = "RabbitmqCluster"
	e, err := ReportEmail(m, map[string]string{"pdb": "https://docs/pdb"}, nil, false, day, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(e.PDF, []byte("%PDF-")) {
		t.Fatalf("not a PDF: %q", e.PDF[:min(20, len(e.PDF))])
	}
	for _, want := range []string{"(Team box)", "(Team pay)", "(teh-1 / box-prod)", "(maxUnavailable: 1)",
		"(This PDB blocks node drains, so it cannot be excluded: it must be fixed. Rule )",
		"(pdb-min-available-all)", "(Intentional? Send this to the SnappCloud bot in Mattermost:)",
		"quorum-no-pdb reason: <why>", "/URI (https://docs/pdb)", "page 1 of"} {
		if !bytes.Contains(e.PDF, []byte(want)) {
			t.Errorf("PDF missing %q", want)
		}
	}
}

// The ignore command is offered only for findings it can silence, above
// the team table, where it is seen.
func TestIgnoreHintOffersIgnoreOnlyWhereItWorks(t *testing.T) {
	const ignoreWord = "the SnappCloud bot"
	blocker := teamFinding("pay", RuleMinAvailableAll, High)
	quorum := teamFinding("pay", RuleQuorumNoPDB, High)

	if only := ignoreHint([]Finding{blocker}); strings.Contains(only, ignoreWord) ||
		!strings.Contains(only, "cannot be excluded: they must be fixed") {
		t.Errorf("blockers only: %s", only)
	}
	mixed := ignoreHint([]Finding{blocker, quorum})
	if !strings.Contains(mixed, ignoreWord) || !strings.Contains(mixed, "cannot be excluded: they must be fixed") {
		t.Errorf("mixed: %s", mixed)
	}
	e, err := ReportEmail(Mailing{Teams: []string{"pay"}, Findings: []Finding{quorum}}, nil, nil, false, day, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if h, tbl := strings.Index(e.HTML, ignoreWord), strings.Index(e.HTML, "<table"); h < 0 || h > tbl {
		t.Errorf("hint not above the table:\n%s", e.HTML)
	}
	if h, tbl := strings.Index(e.Text, ignoreWord), strings.Index(e.Text, "Team "); h < 0 || h > tbl {
		t.Errorf("hint not above the table:\n%s", e.Text)
	}
	if text := FindingsText([]Finding{blocker, quorum}, nil); !strings.Contains(text, "Rule: pdb-min-available-all (cannot be ignored)") ||
		!strings.Contains(text, "Rule: quorum-no-pdb\n") {
		t.Errorf("findings text:\n%s", text)
	}
}

// The email explains every rule it checks, and only those.
func TestReportEmailExplainsTheRulesChecked(t *testing.T) {
	if got := Checks(nil); len(got) != len(Rules) {
		t.Fatalf("%d checks for %d rules", len(got), len(Rules))
	}
	m := Mailing{Teams: []string{"pay"}, Findings: []Finding{teamFinding("pay", RuleQuorumNoPDB, High)}}
	e, err := ReportEmail(m, nil, []string{RuleRedisSingle}, false, day, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{e.Text, e.HTML} {
		if !strings.Contains(part, "What we check") || strings.Contains(part, RuleRedisSingle) {
			t.Errorf("checks:\n%s", part)
		}
	}
	if !strings.Contains(e.Text, "- `pdb-overlap`: two PDBs") || !strings.Contains(e.HTML, "<li><code>pdb-overlap</code>: two PDBs") {
		t.Errorf("pdb-overlap not explained:\n%s\n%s", e.Text, e.HTML)
	}
}

func TestSingleInstanceWarningInEmailAndPDF(t *testing.T) {
	redWords, greenWords := 0, 0
	for _, s := range singleInstanceWarning {
		switch s.Color {
		case warnRed:
			redWords += len(strings.Fields(s.Text))
		case warnGreen:
			greenWords += len(strings.Fields(s.Text))
		}
	}
	if redWords == 0 || redWords > 5 {
		t.Fatalf("red word count = %d, want 1..5", redWords)
	}
	if greenWords < 3 || greenWords > 5 {
		t.Fatalf("green word count = %d, want 3..5", greenWords)
	}

	for _, rule := range []string{RuleRedisSingle, RuleRabbitSingle} {
		m := Mailing{Teams: []string{"pay"}, Findings: []Finding{teamFinding("pay", rule, High)}}
		e, err := ReportEmail(m, nil, nil, false, day, time.UTC)
		if err != nil {
			t.Fatalf("%s: %v", rule, err)
		}
		if w, tbl := strings.Index(e.Text, "Warning: Single-instance workloads"), strings.Index(e.Text, "Team "); w < 0 || w > tbl {
			t.Errorf("%s text missing warning above table:\n%s", rule, e.Text)
		}
		if !strings.Contains(e.HTML, `font-weight:700`) ||
			!strings.Contains(e.HTML, `<span style="color:#d1242f">not resilient</span>`) ||
			!strings.Contains(e.HTML, `<span style="color:#d1242f">downtime</span>`) ||
			!strings.Contains(e.HTML, `<span style="color:#d1242f">your responsibility</span>`) ||
			!strings.Contains(e.HTML, `<span style="color:#1a7f37">always ready to help</span>`) {
			t.Errorf("%s HTML missing bold/red/green warning:\n%s", rule, e.HTML)
		}
		if w, tbl := strings.Index(e.HTML, "Warning: Single-instance workloads"), strings.Index(e.HTML, "<table"); w < 0 || w > tbl {
			t.Errorf("%s HTML warning not above table:\n%s", rule, e.HTML)
		}
		for _, want := range []string{
			"/BaseFont /Helvetica-Bold",
			"(Warning: Single-instance workloads",
			"0.820 0.141 0.184 rg BT",
			"(not resilient)",
			"(downtime)",
			"(your responsibility)",
			"business",
			"impact",
			"ride loss",
			"We kindly suggest",
			"0.102 0.498 0.216 rg BT",
			"always ready to help",
		} {
			if !bytes.Contains(e.PDF, []byte(want)) {
				t.Errorf("%s PDF missing %q", rule, want)
			}
		}
	}

	// Non-single-instance mailings must not include the single-instance warning.
	for _, rule := range []string{RuleMinAvailableAll, RuleQuorumNoPDB} {
		m := Mailing{Teams: []string{"pay"}, Findings: []Finding{teamFinding("pay", rule, High)}}
		e, err := ReportEmail(m, nil, nil, false, day, time.UTC)
		if err != nil {
			t.Fatalf("%s: %v", rule, err)
		}
		if strings.Contains(e.Text, "Single-instance workloads") ||
			strings.Contains(e.HTML, "Single-instance workloads") ||
			bytes.Contains(e.PDF, []byte("Single-instance workloads")) {
			t.Errorf("%s must not include single-instance warning", rule)
		}
	}
}
