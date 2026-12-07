package main

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/snapp-incubator/snappcloud-bot/internal/brain"
	"github.com/snapp-incubator/snappcloud-bot/internal/config"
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
			runner, err := newUnusedPVCRunner(cfg, &brain.Brain{}, nil, time.UTC, log)
			if err != nil {
				t.Fatal(err)
			}
			if _, scheduled := runner.Next(); !scheduled {
				t.Fatal("expected a scheduled PVC report")
			}
		})
	}
}
