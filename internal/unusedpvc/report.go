// Package unusedpvc emails unused PVC findings to the admins of each owning team.
package unusedpvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/bestpractice"
	"github.com/snapp-incubator/snappcloud-bot/internal/mail"
)

const toolAudit = "unused_pvc_audit"

type claim struct {
	Namespace string   `json:"namespace"`
	Name      string   `json:"name"`
	Team      string   `json:"team"`
	ScaledBy  []string `json:"scaledBy"`
}

type Sender interface {
	Send(context.Context, mail.Message) ([]string, error)
}

type notice struct {
	cluster string
	team    string
	message mail.Message
}

type Options struct {
	Clusters     []string
	Cc           []string
	SendInterval time.Duration
	// Recipient sends every team notice only to this address when set.
	Recipient string
}

// Run syncs labels and sends one report per team per cluster where SMTP is enabled.
func Run(ctx context.Context, caller bestpractice.Caller, smtp Sender, labels *Labeler, opts Options, log *slog.Logger) (int, error) {
	sent := 0
	var (
		notices []notice
		issues  []error
	)
	for _, cluster := range opts.Clusters {
		if !labels.enabled(cluster) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return sent, errors.Join(append(issues, err)...)
		}
		result, err := labels.sync(ctx, cluster)
		if err != nil {
			issues = append(issues, fmt.Errorf("%s: sync PVC candidate labels: %w", cluster, err))
			continue
		}
		log.Info("unused PVC label update", "cluster", cluster, "labeled", result.Labeled, "cleared", result.Cleared,
			"failed", result.Failed)
		if result.Failed > 0 {
			issues = append(issues, fmt.Errorf("%s: %d PVC label updates failed", cluster, result.Failed))
		}
	}
	if smtp == nil {
		return sent, errors.Join(issues...)
	}
	for _, cluster := range opts.Clusters {
		if err := ctx.Err(); err != nil {
			return sent, errors.Join(append(issues, err)...)
		}
		mailings, err := collect(ctx, caller, cluster)
		if err != nil {
			issues = append(issues, fmt.Errorf("%s: %w", cluster, err))
		}
		notices = append(notices, mailings...)
	}

	for i, n := range notices {
		if i > 0 && opts.SendInterval > 0 {
			timer := time.NewTimer(opts.SendInterval)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return sent, errors.Join(append(issues, ctx.Err())...)
			}
		}
		if err := ctx.Err(); err != nil {
			return sent, errors.Join(append(issues, err)...)
		}
		n.message.Cc = opts.Cc
		if opts.Recipient != "" {
			n.message.To = []string{opts.Recipient}
			n.message.Cc = nil
		}
		rejected, err := smtp.Send(ctx, n.message)
		switch {
		case err != nil:
			issues = append(issues, fmt.Errorf("%s/%s: send PVC notice: %w", n.cluster, n.team, err))
		case len(rejected) > 0:
			issues = append(issues, fmt.Errorf("%s/%s: PVC notice only partially delivered (%d recipients rejected)", n.cluster, n.team, len(rejected)))
		default:
			sent++
			log.Info("unused PVC notice sent", "cluster", n.cluster, "team", n.team, "recipients", len(n.message.To))
		}
	}
	return sent, errors.Join(issues...)
}

func scanClaims(ctx context.Context, caller bestpractice.Caller, cluster string) ([]claim, error) {
	raw, err := caller.CallSystemTool(ctx, cluster, toolAudit, map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", toolAudit, err)
	}
	var report struct {
		Items []claim `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		return nil, fmt.Errorf("decode %s: %w", toolAudit, err)
	}
	if report.Items == nil {
		return nil, fmt.Errorf("%s returned no items field", toolAudit)
	}
	for _, pvc := range report.Items {
		if pvc.Namespace == "" || pvc.Name == "" {
			return nil, fmt.Errorf("%s returned a PVC without a namespace or name", toolAudit)
		}
	}
	return report.Items, nil
}

func collect(ctx context.Context, caller bestpractice.Caller, cluster string) ([]notice, error) {
	claims, err := scanClaims(ctx, caller, cluster)
	if err != nil || len(claims) == 0 {
		return nil, err
	}

	byTeam := make(map[string][]claim)
	unowned := 0
	for _, pvc := range claims {
		if pvc.Team == "" {
			unowned++
			continue
		}
		byTeam[pvc.Team] = append(byTeam[pvc.Team], pvc)
	}
	var issues []error
	if unowned > 0 {
		issues = append(issues, fmt.Errorf("%d PVCs had no owning team", unowned))
	}
	if len(byTeam) == 0 {
		return nil, errors.Join(issues...)
	}

	raw, err := caller.CallSystemTool(ctx, cluster, bestpractice.ToolTeams, map[string]any{})
	if err != nil {
		return nil, errors.Join(append(issues, fmt.Errorf("%s: %w", bestpractice.ToolTeams, err))...)
	}
	var teams struct {
		Teams []bestpractice.Team `json:"teams"`
	}
	if err := json.Unmarshal([]byte(raw), &teams); err != nil {
		return nil, errors.Join(append(issues, fmt.Errorf("decode %s: %w", bestpractice.ToolTeams, err))...)
	}
	admins := make(map[string][]string, len(teams.Teams))
	for _, team := range teams.Teams {
		admins[team.Team] = team.Admins
	}

	var teamNames []string
	for team := range byTeam {
		teamNames = append(teamNames, team)
	}
	slices.Sort(teamNames)
	var notices []notice
	for _, team := range teamNames {
		to := admins[team]
		if len(to) == 0 {
			issues = append(issues, fmt.Errorf("no admins for team %q (%d PVCs)", team, len(byTeam[team])))
			continue
		}
		claims := byTeam[team]
		notices = append(notices, notice{cluster: cluster, team: team, message: noticeMessage(cluster, team, to, claims)})
	}
	return notices, errors.Join(issues...)
}
