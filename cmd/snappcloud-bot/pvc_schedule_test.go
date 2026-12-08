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
			pvc, err := newPVCReports(cfg, "", nil, &brain.Brain{}, nil, time.UTC, log)
			if err != nil {
				t.Fatal(err)
			}
			runner := pvc.newRunner(nil)
			if _, scheduled := runner.Next(); !scheduled {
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
		AdminChannel:   "admins",
		Clusters:       []string{"teh1"},
		LabelEndpoints: map[string]string{"teh1": "http://localhost:8080/storage/mcp"},
		LabelTokenEnv:  tokenEnv,
	}, "", nil, b, smtp, time.UTC, log)
	if err != nil {
		t.Fatal(err)
	}
	runner := pvc.newRunner(nil)
	if _, scheduled := runner.Next(); scheduled {
		t.Fatal("manual PVC report enabled the schedule")
	}
}

func TestPVCReportsValidatesRecipientsAndAdminChannel(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := brain.New(brain.Options{Clusters: []brain.Cluster{{Name: "teh1"}}}, log)
	smtp, err := mail.New(mail.Config{Host: "mail.example.com", From: "reports@example.com"})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := newPVCReports(config.UnusedPVCs{
		Enabled:  true,
		Path:     filepath.Join(t.TempDir(), "unused-pvcs.json"),
		Schedule: "every saturday at 06:00",
		Recipients: config.ReportRecipients{
			Groups: [][]string{{"pay"}, {"core", "pay"}},
		},
	}, "", nil, b, nil, time.UTC, log); err == nil {
		t.Fatal("expected duplicate team across groups to fail validation")
	}

	if _, err := newPVCReports(config.UnusedPVCs{
		Enabled:  true,
		Path:     filepath.Join(t.TempDir(), "unused-pvcs.json"),
		Schedule: "every saturday at 06:00",
	}, "", nil, b, smtp, time.UTC, log); err == nil {
		t.Fatal("expected missing adminChannel when mail is configured to fail")
	}

	pvc, err := newPVCReports(config.UnusedPVCs{
		Enabled:  true,
		Path:     filepath.Join(t.TempDir(), "unused-pvcs.json"),
		Schedule: "every saturday at 06:00",
		Cc:       []string{"legacy-cc@example.com"},
		Recipients: config.ReportRecipients{
			Groups: [][]string{{"box", "box-ai"}},
			Others: []string{"others@example.com"},
			Cc:     []string{"cto@example.com"},
		},
	}, "fallback-admins", nil, b, smtp, time.UTC, log)
	if err != nil {
		t.Fatalf("expected valid recipients config with fallback adminChannel to succeed, got %v", err)
	}
	if pvc.adminChannel != "fallback-admins" {
		t.Fatalf("adminChannel = %q, want fallback-admins", pvc.adminChannel)
	}
}
