package bot

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/authzclient"
	"github.com/snapp-incubator/snappcloud-bot/internal/bestpractice"
	"github.com/snapp-incubator/snappcloud-bot/internal/mattermost"
	"github.com/snapp-incubator/snappcloud-bot/internal/schedule"
	"github.com/snapp-incubator/snappcloud-bot/internal/unusedpvc"
)

// PVCReportOptions configures the scheduled and manual unused PVC report.
type PVCReportOptions struct {
	Store        *unusedpvc.Store
	Collect      func(context.Context) unusedpvc.Inventory
	SyncLabels   func(context.Context) map[string]string
	Clusters     []string
	AdminChannel string
	Messenger    reportMessenger
	Mailer       reportMailer
	Routing      bestpractice.Routing
	Location     *time.Location
	Pace         time.Duration
	RetryWait    time.Duration
}

type pvcReportFeature struct {
	PVCReportOptions
	runner reportRunner
	now    func() time.Time
}

func newPVCReportFeature(o *PVCReportOptions) *pvcReportFeature {
	if o == nil {
		return nil
	}
	if o.Pace <= 0 {
		o.Pace = 15 * time.Second
	}
	if o.RetryWait <= 0 {
		o.RetryWait = time.Minute
	}
	if o.Location == nil {
		o.Location = time.Local
	}
	return &pvcReportFeature{PVCReportOptions: *o, now: time.Now}
}

// SetPVCRunner registers the runner shared by scheduled and manual PVC reports.
func (s *Service) SetPVCRunner(r reportRunner) {
	if s.pvc != nil {
		s.pvc.runner = r
	}
}

func (s *Service) hasPVCAdminAccess(scope authzclient.Scope) bool {
	if s.pvc == nil {
		return false
	}
	if len(s.pvc.Clusters) == 0 {
		return scope.HasClusterWide()
	}
	for _, cluster := range s.pvc.Clusters {
		if !scope[cluster].ClusterWide {
			return false
		}
	}
	return true
}

// BuildPVCReport syncs candidate labels (when configured), audits unused PVCs,
// stores the report as pending, and posts its preview to AdminChannel.
func (s *Service) BuildPVCReport(ctx context.Context) error {
	pf := s.pvc
	var labelErrors map[string]string
	if pf.SyncLabels != nil {
		labelErrors = pf.SyncLabels(ctx)
	}
	inv := pf.Collect(ctx)
	for c, err := range inv.Failed {
		s.log.Warn("unused PVC report: cluster not scanned", "cluster", c, "err", err)
	}
	if len(inv.Scanned) == 0 {
		var b strings.Builder
		b.WriteString("⚠️ The unused PVC report could not run: no cluster could be read.\n")
		for _, c := range bestpractice.SortedKeys(inv.Failed) {
			fmt.Fprintf(&b, "- %s: %s\n", c, bestpractice.FirstLine(inv.Failed[c], 200))
		}
		_ = s.post(ctx, pf.AdminChannel, "", b.String())
		return errors.New("no cluster could be read")
	}

	r := &unusedpvc.Report{
		Claims:  inv.Claims,
		Unowned: inv.Unowned,
		Admins:  inv.Admins,
		Scanned: inv.Scanned,
	}
	if len(inv.Failed) > 0 {
		r.Failed = inv.Failed
	}
	if len(labelErrors) > 0 {
		r.LabelErrors = labelErrors
	}

	superseded, err := pf.Store.Add(r, pf.now())
	if err != nil {
		s.log.Error("persist unused PVC report", "err", err)
	}
	rep, err := pf.Store.Get(r.ID, pf.now())
	if err != nil {
		return err
	}
	for _, old := range superseded {
		if old.RootID != "" {
			_ = s.post(ctx, pf.AdminChannel, old.RootID,
				fmt.Sprintf("⏭️ Superseded by report `%s` before anyone approved it; nothing was sent.", rep.ID))
		}
	}

	root, err := pf.Messenger.CreatePostID(ctx, pf.AdminChannel, unusedpvc.PreviewRoot(rep, pf.Routing, pf.Location), "")
	if err != nil {
		return fmt.Errorf("post PVC preview: %w", err)
	}
	if _, err := pf.Store.Update(rep.ID, pf.now(), func(r *unusedpvc.Report) error {
		r.RootID = root
		return nil
	}); err != nil {
		s.log.Error("record PVC preview post", "report", rep.ID, "err", err)
	}
	if err := s.post(ctx, pf.AdminChannel, root, unusedpvc.PreviewDetail(rep, pf.Routing)); err != nil {
		return fmt.Errorf("post PVC preview detail: %w", err)
	}
	s.log.Info("unused PVC report built", "report", rep.ID, "claims", len(rep.Claims),
		"unowned", len(rep.Unowned), "teams", len(rep.Teams()), "failed", len(inv.Failed))
	return nil
}

// PVCReportSlotSkipped notifies AdminChannel when a scheduled PVC slot was missed past CatchUp.
func (s *Service) PVCReportSlotSkipped(slot, next time.Time) {
	pf := s.pvc
	msg := fmt.Sprintf("⚠️ The unused PVC report due %s was skipped: it was already later than "+
		"`unusedPVCs.catchUp` allows (the bot was down, or the schedule changed). "+
		"The next scheduled run is %s; `report run pvc` builds one now.",
		bestpractice.FormatTime(slot, pf.Location), bestpractice.FormatTime(next, pf.Location))
	if err := s.post(context.Background(), pf.AdminChannel, "", msg); err != nil {
		s.log.Warn("unused PVC report: could not post skipped slot", "slot", slot, "err", err)
	}
}

func (s *Service) pvcRunCommand(p mattermost.Post) string {
	if msg := s.pvcDo("manual", s.BuildPVCReport); msg != "" {
		return msg
	}
	where := "in the report channel"
	if p.ChannelID == s.pvc.AdminChannel {
		where = "in this channel"
	}
	return fmt.Sprintf("🔎 Scanning every cluster for unused PVCs now. The preview posts %s when it is ready; "+
		"nothing goes to any team until someone approves it.", where)
}

func (s *Service) pvcDo(kind string, fn func(context.Context) error) string {
	if s.pvc.runner == nil {
		return "🚫 The PVC report runner is not running in this instance."
	}
	switch err := s.pvc.runner.Do(kind, fn); {
	case errors.Is(err, schedule.ErrSlotRunnerBusy):
		return "⏳ Another PVC report job is running (" + err.Error() + "). Try again when it finishes."
	case err != nil:
		return "🚫 Could not start: " + err.Error() + "."
	}
	return ""
}

func (s *Service) pvcStatusLine() string {
	pf := s.pvc
	var b strings.Builder
	if r, ok := pf.Store.Latest(pf.now()); ok {
		b.WriteString(unusedpvc.StatusLine(r, pf.Location))
	} else {
		b.WriteString("No unused PVC report has been built yet.")
	}
	if pf.runner != nil {
		if next, ok := pf.runner.Next(); ok {
			fmt.Fprintf(&b, "\nNext scheduled PVC run: %s.", bestpractice.FormatTime(next, pf.Location))
		} else {
			b.WriteString("\nNo PVC schedule is configured; `report run pvc` builds one.")
		}
	}
	return b.String()
}

func (s *Service) pvcNotPendingReason(r unusedpvc.Report) string {
	loc := s.pvc.Location
	switch r.Status {
	case bestpractice.StatusSending:
		return fmt.Sprintf("Report `%s` is being sent now (approved by %s).", r.ID, r.DecidedBy)
	case bestpractice.StatusSent:
		return fmt.Sprintf("Report `%s` was already sent, approved by %s at %s.", r.ID, r.DecidedBy,
			bestpractice.FormatTime(r.DecidedAt, loc))
	case bestpractice.StatusRejected:
		return fmt.Sprintf("Report `%s` was rejected by %s at %s.", r.ID, r.DecidedBy,
			bestpractice.FormatTime(r.DecidedAt, loc))
	case bestpractice.StatusExpired:
		if r.SupersededBy != "" {
			return fmt.Sprintf("Report `%s` expired: report `%s` replaced it.", r.ID, r.SupersededBy)
		}
		return fmt.Sprintf("Report `%s` expired at %s: its data is too old to send. `report run pvc` builds a fresh one.",
			r.ID, bestpractice.FormatTime(r.Expires, loc))
	}
	return ""
}

func (s *Service) pendingPVCReport(id string) (unusedpvc.Report, string) {
	r, err := s.pvc.Store.Get(id, s.pvc.now())
	if err != nil {
		return r, fmt.Sprintf("❔ No report `%s`. `report status` shows the latest.", id)
	}
	if r.Status != bestpractice.StatusPending {
		return r, s.pvcNotPendingReason(r)
	}
	return r, ""
}

func (s *Service) pvcApprove(identity, id string) string {
	r, why := s.pendingPVCReport(id)
	if why != "" {
		return why
	}
	mailings := unusedpvc.Mailings(s.pvc.Routing, r.Sendable(), r.Admins)
	if len(mailings) == 0 {
		return fmt.Sprintf("Report `%s` has nothing to send to any team. `report reject %s` closes it.", id, id)
	}
	if msg := s.pvcDo("approve", func(ctx context.Context) error {
		return s.deliverPVCReport(ctx, id, identity)
	}); msg != "" {
		return msg
	}
	teams := 0
	for _, m := range mailings {
		teams += len(m.Teams)
	}
	return fmt.Sprintf("✅ Approved `%s`. Re-checking the clusters, then sending %d emails for %d teams; "+
		"the result posts in the report thread.", id, len(mailings), teams)
}

func (s *Service) pvcReject(ctx context.Context, identity, id string) string {
	pf := s.pvc
	now := pf.now()
	r, err := pf.Store.Update(id, now, func(r *unusedpvc.Report) error {
		if r.Status != bestpractice.StatusPending {
			return errNotPending
		}
		r.Status, r.DecidedBy, r.DecidedAt = bestpractice.StatusRejected, identity, now
		return nil
	})
	switch {
	case errors.Is(err, bestpractice.ErrNotFound):
		return fmt.Sprintf("❔ No report `%s`. `report status` shows the latest.", id)
	case errors.Is(err, errNotPending):
		return s.pvcNotPendingReason(r)
	case err != nil:
		return "🚫 " + err.Error()
	}
	if r.RootID != "" {
		_ = s.post(ctx, pf.AdminChannel, r.RootID, fmt.Sprintf("❌ Rejected by %s. Nothing was sent.", identity))
	}
	return fmt.Sprintf("❌ Rejected `%s`. Nothing was sent.", id)
}

func (s *Service) pvcExclude(id string, teams []string) string {
	if len(teams) == 0 {
		return fmt.Sprintf("Which teams? `report exclude %s <team>[,<team>]`.", id)
	}
	var unknown []string
	r, err := s.pvc.Store.Update(id, s.pvc.now(), func(r *unusedpvc.Report) error {
		if r.Status != bestpractice.StatusPending {
			return errNotPending
		}
		has := map[string]bool{}
		for _, c := range r.Claims {
			has[c.Team] = true
		}
		for _, t := range teams {
			switch {
			case !has[t] || t == "":
				unknown = append(unknown, t)
			case !contains(r.Excluded, t):
				r.Excluded = append(r.Excluded, t)
			}
		}
		if len(unknown) > 0 {
			return errUnknownTeam
		}
		sort.Strings(r.Excluded)
		return nil
	})
	switch {
	case errors.Is(err, bestpractice.ErrNotFound):
		return fmt.Sprintf("❔ No report `%s`. `report status` shows the latest.", id)
	case errors.Is(err, errNotPending):
		return s.pvcNotPendingReason(r)
	case errors.Is(err, errUnknownTeam):
		return fmt.Sprintf("❔ Report `%s` has no unused PVCs for %s; nothing was changed.", id, strings.Join(unknown, ", "))
	case err != nil:
		return "🚫 " + err.Error()
	}
	return fmt.Sprintf("Excluded %s from `%s`. It now goes to %d teams with %d unused PVCs.",
		strings.Join(teams, ", "), id, len(r.Teams()), len(r.Sendable()))
}

func (s *Service) pvcPreview(id, team string) string {
	pf := s.pvc
	r, err := pf.Store.Get(id, pf.now())
	if err != nil {
		return fmt.Sprintf("❔ No report `%s`. `report status` shows the latest.", id)
	}
	var claims []unusedpvc.Claim
	for _, c := range r.Claims {
		if c.Team == team {
			claims = append(claims, c)
		}
	}
	if len(claims) == 0 {
		return fmt.Sprintf("Report `%s` has no unused PVCs for team `%s`.", id, team)
	}
	if contains(r.Excluded, team) {
		return fmt.Sprintf("Team `%s` is **excluded** from report `%s`, so nothing is sent for it. Its unused PVCs:\n```text\n%s```",
			team, id, unusedpvc.ClaimsText(claims))
	}
	m, _ := unusedpvc.MailingOf(unusedpvc.Mailings(pf.Routing, r.Sendable(), r.Admins), team)
	msg := unusedpvc.NoticeMessage(m.Teams, m.To, m.Cc, m.Items)
	return fmt.Sprintf("_The email that carries `%s`'s unused PVCs (%s)._\n\n"+
		"**To:** %s\n**Cc:** %s\n**Subject:** %s\n```text\n%s```",
		team, m.Name, orNone(m.To), orNone(m.Cc), msg.Subject, msg.Text)
}

func (s *Service) deliverPVCReport(ctx context.Context, id, by string) error {
	pf := s.pvc
	now := pf.now()
	r, err := pf.Store.Update(id, now, func(r *unusedpvc.Report) error {
		if r.Status != bestpractice.StatusPending {
			return errNotPending
		}
		r.Status, r.DecidedBy, r.DecidedAt = bestpractice.StatusSending, by, now
		return nil
	})
	if err != nil {
		return err
	}

	send, d := s.recheckPVCReport(ctx, r)
	s.sendPVCMailings(ctx, unusedpvc.Mailings(pf.Routing, send, r.Admins), d)

	r, err = pf.Store.Update(id, pf.now(), func(r *unusedpvc.Report) error {
		r.Status, r.Delivery = bestpractice.StatusSent, d
		return nil
	})
	if err != nil {
		s.log.Error("record unused PVC delivery", "report", id, "err", err)
	}
	s.log.Info("unused PVC report sent", "report", id, "by", by, "sent", len(d.Sent),
		"sendFailed", len(d.SendFailed), "unrouted", len(d.Unrouted), "rejected", len(d.Rejected),
		"interrupted", d.Interrupted)
	if r.RootID != "" {
		_ = s.post(ctx, pf.AdminChannel, r.RootID, unusedpvc.DeliverySummary(r, pf.Location))
	}
	return nil
}

func (s *Service) recheckPVCReport(ctx context.Context, r unusedpvc.Report) ([]unusedpvc.Claim, *bestpractice.Delivery) {
	pf := s.pvc
	inv := pf.Collect(ctx)
	var current []unusedpvc.Claim
	for _, c := range inv.Claims {
		if c.Team != "" && !contains(r.Excluded, c.Team) {
			current = append(current, c)
		}
	}
	send, resolved, held, unverified := unusedpvc.Intersect(r.Sendable(), current, toSet(inv.Scanned))
	d := &bestpractice.Delivery{Resolved: resolved, Held: held, Unverified: unverified}
	if len(inv.Failed) > 0 {
		d.RecheckFailed = inv.Failed
		for c, err := range inv.Failed {
			s.log.Warn("unused PVC report: re-check failed; sending as previewed", "report", r.ID, "cluster", c, "err", err)
		}
	}
	return send, d
}

func (s *Service) sendPVCMailings(ctx context.Context, ms []bestpractice.TeamGroup[unusedpvc.Claim], d *bestpractice.Delivery) {
	pf := s.pvc
	for i, m := range ms {
		if ctx.Err() != nil {
			d.Interrupted = true
			return
		}
		if i > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(pf.Pace):
			}
		}
		if !m.Recipients() {
			s.log.Warn("unused PVC report: email has nobody to go to", "email", m.Name)
			d.Unrouted = append(d.Unrouted, m.Name)
			continue
		}
		msg := unusedpvc.NoticeMessage(m.Teams, m.To, m.Cc, m.Items)
		s.sendEmailWithRetry(ctx, pf.Mailer, "unused PVC report", m.Name, msg, pf.RetryWait, d)
	}
}

func (s *Service) pvcResend(identity, id string) string {
	r, err := s.pvc.Store.Get(id, s.pvc.now())
	if err != nil {
		return fmt.Sprintf("❔ No report `%s`. `report status` shows the latest.", id)
	}
	if r.Status != bestpractice.StatusSent {
		if r.Status == bestpractice.StatusPending {
			return fmt.Sprintf("Report `%s` is not sent yet: `report approve %s` sends it.", id, id)
		}
		return s.pvcNotPendingReason(r)
	}
	d := r.Delivery
	if d == nil || (len(d.SendFailed) == 0 && !d.Interrupted) {
		return fmt.Sprintf("Every email of report `%s` went out; there is nothing to resend.", id)
	}
	if msg := s.pvcDo("resend", func(ctx context.Context) error {
		return s.resendPVCReport(ctx, id, identity)
	}); msg != "" {
		return msg
	}
	what := "the emails that did not go out"
	if len(d.SendFailed) > 0 && !d.Interrupted {
		what = strings.Join(d.SendFailed, ", ")
	}
	return fmt.Sprintf("🔁 Re-checking the clusters, then sending again %s; the result posts in the report thread.", what)
}

func (s *Service) resendPVCReport(ctx context.Context, id, by string) error {
	pf := s.pvc
	r, err := pf.Store.Update(id, pf.now(), func(r *unusedpvc.Report) error {
		if r.Status != bestpractice.StatusSent || r.Delivery == nil {
			return errNotPending
		}
		r.Status = bestpractice.StatusSending
		return nil
	})
	if err != nil {
		return err
	}
	old := *r.Delivery

	send, _ := s.recheckPVCReport(ctx, r)
	var todo []bestpractice.TeamGroup[unusedpvc.Claim]
	now := map[string]bool{}
	for _, m := range unusedpvc.Mailings(pf.Routing, send, r.Admins) {
		now[m.Name] = true
		if !contains(old.Sent, m.Name) {
			todo = append(todo, m)
		}
	}
	run := &bestpractice.Delivery{}
	s.sendPVCMailings(ctx, todo, run)

	d := old
	d.Sent = union(old.Sent, run.Sent)
	var failed []string
	for _, n := range union(old.SendFailed, run.SendFailed) {
		if now[n] && !contains(run.Sent, n) {
			failed = append(failed, n)
		}
	}
	d.SendFailed = failed
	d.Unrouted = union(old.Unrouted, run.Unrouted)
	d.Rejected = union(old.Rejected, run.Rejected)
	d.Interrupted = run.Interrupted

	r, err = pf.Store.Update(id, pf.now(), func(r *unusedpvc.Report) error {
		r.Status, r.Delivery = bestpractice.StatusSent, &d
		return nil
	})
	if err != nil {
		s.log.Error("record unused PVC resend", "report", id, "err", err)
	}
	s.log.Info("unused PVC report resent", "report", id, "by", by, "tried", len(todo), "sent", len(run.Sent),
		"sendFailed", len(d.SendFailed), "interrupted", d.Interrupted)
	if r.RootID != "" {
		head := fmt.Sprintf("🔁 Resend by %s: %d of the %d emails tried went out.\n\n", by, len(run.Sent), len(todo))
		if len(todo) == 0 {
			head = fmt.Sprintf("🔁 Resend by %s: nothing left to send; the PVCs of the emails that failed are resolved.\n\n", by)
		}
		_ = s.post(ctx, pf.AdminChannel, r.RootID, head+unusedpvc.DeliverySummary(r, pf.Location))
	}
	return nil
}

func (s *Service) isPVCReportID(id string) bool {
	if s.pvc == nil {
		return false
	}
	_, err := s.pvc.Store.Get(id, s.pvc.now())
	return err == nil
}

func (s *Service) isReportChannel(channelID string) bool {
	return (s.report != nil && channelID == s.report.AdminChannel) ||
		(s.pvc != nil && channelID == s.pvc.AdminChannel)
}

func (s *Service) reportChannelCheck(p mattermost.Post, adminChannel string) (string, bool) {
	if p.IsDirect() || p.ChannelID == adminChannel {
		return "", true
	}
	return "Report commands work in the cloud-admin report channel, or in a direct message with me.", false
}
