package main

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/brain"
	"github.com/snapp-incubator/snappcloud-bot/internal/config"
	"github.com/snapp-incubator/snappcloud-bot/internal/mail"
)

func TestUnusedPVCRunnerWithFixedSchedules(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, spec := range []string{
		"every day at 09:00",
		"every saturday at 06:00",
		"biweekly on saturdays at 06:00",
	} {
		t.Run(spec, func(t *testing.T) {
			cfg := config.UnusedPVCs{
				Enabled:  true,
				Path:     filepath.Join(t.TempDir(), "unused-pvcs.json"),
				Schedule: spec,
			}
			pvc, err := newPVCReports(cfg, &brain.Brain{}, nil, time.UTC, log)
			if err != nil {
				t.Fatal(err)
			}
			if _, scheduled := pvc.runner.Next(); !scheduled {
				t.Fatal("expected a scheduled PVC report")
			}
		})
	}
}

func TestPVCReportsAcceptsLabelsWithTheScheduleDisabled(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	const tokenEnv = "UNUSED_PVC_LABEL_TOKEN"
	t.Setenv(tokenEnv, strings.Repeat("a", 32))
	smtp, err := mail.New(mail.Config{Host: "mail.example.com", From: "reports@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	b := brain.New(brain.Options{Clusters: []brain.Cluster{{Name: "teh1"}}}, log)
	pvc, err := newPVCReports(config.UnusedPVCs{
		Clusters:       []string{"teh1"},
		LabelEndpoints: map[string]string{"teh1": "http://localhost:8080/storage/mcp"},
		LabelTokenEnv:  tokenEnv,
	}, b, smtp, time.UTC, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, scheduled := pvc.runner.Next(); scheduled {
		t.Fatal("manual PVC report enabled the schedule")
	}
}
