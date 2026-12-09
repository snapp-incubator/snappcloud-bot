package bot

import (
	"context"
	"errors"
	"strings"

	"github.com/snapp-incubator/snappcloud-bot/internal/botoauth"
	"github.com/snapp-incubator/snappcloud-bot/internal/brain"
	"github.com/snapp-incubator/snappcloud-bot/internal/mattermost"
)

type Pardis struct {
	Links               *botoauth.Links
	Verify              func(ctx context.Context, token, email string) error
	Answer              func(ctx context.Context, token, user, query, history, reqID string) (string, error)
	TrustDirectoryEmail bool
}

func (s *Service) SetPardis(p *Pardis) { s.pardis = p }
func (s *Service) pardisDM(ctx context.Context, p mattermost.Post, user mattermost.User, query, id string) error {
	if !p.IsDirect() {
		s.replyTo(ctx, p, "Send me a direct message to query Pardis with your own account.")
		return nil
	}
	if user.ID != p.UserID || user.Email == "" || !user.EmailVerified && !s.pardis.TrustDirectoryEmail {
		s.replyTo(ctx, p, "Set and verify your Mattermost work email before linking Pardis.")
		return nil
	}
	service := s.pardis
	key := "pardis-user-intent:" + convKeyFor(user.ID, p)
	switch strings.ToLower(strings.TrimSpace(query)) {
	case "connect pardis":
		s.conv.forget(key)
		s.replyTo(ctx, p, "Sign in to Pardis with your work account: "+service.Links.Start(user.ID, user.Email))
		return nil
	case "disconnect pardis":
		s.conv.forget(key)
		if err := service.Links.Disconnect(ctx, user.ID); err != nil {
			s.replyTo(ctx, p, "Could not confirm Pardis revocation. Retry disconnect pardis.")
			return nil
		}
		s.replyTo(ctx, p, "Pardis disconnected.")
		return nil
	}
	token, err := service.Links.Token(ctx, user.ID)
	if errors.Is(err, botoauth.ErrUnlinked) {
		s.conv.forget(key)
		s.replyTo(ctx, p, "Send `connect pardis` to link your account.")
		return nil
	}
	if err != nil {
		s.replyTo(ctx, p, "Pardis login unavailable. Try again shortly.")
		return nil
	}
	if err = service.Verify(ctx, token, user.Email); err != nil {
		if errors.Is(err, brain.ErrPardisUnauthorized) {
			s.pardisExpired(ctx, p, user.ID, token, key)
			return nil
		}
		if errors.Is(err, brain.ErrIdentityMismatch) {
			s.replyTo(ctx, p, "This Pardis login does not match your Mattermost identity. Send `connect pardis` and use your matching work account.")
			return nil
		}
		s.replyTo(ctx, p, "Pardis is temporarily unavailable. Your connection is preserved; try again shortly.")
		return nil
	}
	history := s.conv.get(key)
	result, err := service.Answer(ctx, token, user.Email, query, history, id)
	if errors.Is(err, brain.ErrPardisUnauthorized) {
		s.pardisExpired(ctx, p, user.ID, token, key)
		return nil
	}
	if err != nil {
		s.replyTo(ctx, p, msgAgentError)
		return nil
	}
	clean := sanitize(result)
	if clean == "" {
		s.replyTo(ctx, p, msgEmptyAnswer)
		return nil
	}
	// Keep the user's questions for follow-ups. Fetch authorized data again on
	// each turn so a role change cannot expose saved MCP results.
	s.conv.put(key, trimTranscript(history+"\nUser: "+query))
	s.replyTo(ctx, p, clean)
	return nil
}

func (s *Service) pardisExpired(ctx context.Context, p mattermost.Post, userID, token, historyKey string) {
	s.conv.forget(historyKey)
	if err := s.pardis.Links.Invalidate(userID, token); err != nil {
		s.replyTo(ctx, p, "Pardis could not clear the rejected session. Try again shortly.")
		return
	}
	s.replyTo(ctx, p, "Pardis rejected your session. Retry your request or send `connect pardis` to sign in again.")
}
