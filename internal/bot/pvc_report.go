package bot

import (
	"context"
	"errors"
	"fmt"
	"net/mail"

	"github.com/snapp-incubator/snappcloud-bot/internal/mattermost"
	"github.com/snapp-incubator/snappcloud-bot/internal/schedule"
)

// SetPVCReport registers the runner shared by scheduled and manual PVC reports.
func (s *Service) SetPVCReport(runner *schedule.SlotRunner, clusters []string, run func(context.Context, string) (int, error)) {
	s.pvcRunner = runner
	s.pvcReportClusters = clusters
	s.pvcRun = run
}

func (s *Service) runPVCReport(ctx context.Context, p mattermost.Post, user mattermost.User, identity string) string {
	if s.pvcRunner == nil {
		return "The PVC report is unavailable on this bot."
	}
	scope, err := s.resolver.Resolve(ctx, identity)
	if err != nil {
		return msgBackendError
	}
	for _, cluster := range s.pvcReportClusters {
		if !scope[cluster].ClusterWide {
			return "The PVC report requires cluster-admin access to every configured PVC report cluster."
		}
	}

	if user.ID != p.UserID {
		return "I couldn't confirm the Mattermost account for this email test."
	}
	// Mattermost can hide EmailVerified when the bot reads another user's
	// profile. The email goes to the account's profile address.
	address, err := mail.ParseAddress(user.Email)
	if err != nil {
		return "Set a valid email address on your Mattermost profile before running the PVC email test."
	}
	err = s.pvcRunner.Do("manual", func(ctx context.Context) error {
		sent, err := s.pvcRun(ctx, address.Address)
		reply := fmt.Sprintf("PVC report finished. I sent %d team report email(s) to your Mattermost profile address.", sent)
		if err != nil {
			reply += " Check the bot logs for errors during labeling, scanning, or delivery."
		}
		replyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postTimeout)
		defer cancel()
		s.replyTo(replyCtx, p, reply)
		return err
	})
	if errors.Is(err, schedule.ErrSlotRunnerBusy) {
		return "A PVC report is already running. Try again when it finishes."
	}
	if err != nil {
		return "The PVC report could not start. Try again shortly."
	}
	return "The PVC report is running. I’ll send the reports to your Mattermost profile address."
}
