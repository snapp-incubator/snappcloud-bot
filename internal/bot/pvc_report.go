package bot

import (
	"context"
	"net/mail"

	"github.com/snapp-incubator/snappcloud-bot/internal/mattermost"
)

// SetPVCEmailTest supplies the SMTP sample sender when report mail is enabled.
func (s *Service) SetPVCEmailTest(send func(context.Context, string) error) {
	s.pvcEmailTest = send
}

func (s *Service) sendPVCEmailTest(ctx context.Context, p mattermost.Post, user mattermost.User, identity string) string {
	if s.pvcEmailTest == nil {
		return "Report email is unavailable on this bot."
	}
	scope, err := s.resolver.Resolve(ctx, identity)
	if err != nil {
		return msgBackendError
	}
	if !scope.HasClusterWide() {
		return "The PVC email test is for cluster admins."
	}
	address, err := mail.ParseAddress(user.Email)
	if !user.EmailVerified || user.ID != p.UserID || err != nil {
		return "Verify your Mattermost email before running the PVC email test."
	}
	if err := s.pvcEmailTest(ctx, address.Address); err != nil {
		s.log.Warn("PVC test email failed", "err", err)
		return "The PVC test email could not be sent. Check the bot logs for the SMTP error."
	}
	return "I sent a sample unused PVC report to your verified Mattermost email."
}
