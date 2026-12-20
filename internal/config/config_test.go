package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLoadReportRecipientsGroups(t *testing.T) {
	base := `
mattermost:
  url: https://mm.example.com
agent:
  llm:
    baseURL: https://llm.example.com
    model: test-model
  clusters:
    - name: teh1
authz:
  regions:
    - name: teh1
      url: https://authz.example.com
`
	t.Run("object format", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		data := base + `
bestPractice:
  recipients:
    groups:
      - additionalReceivers:
          - lead@example.com
        teams: [team-a, team-b]
      - teams: [team-c]
`
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		groups := cfg.BestPractice.Recipients.Groups
		if len(groups) != 2 {
			t.Fatalf("groups = %+v", groups)
		}
		if !slices.Equal(groups[0].AdditionalReceivers, []string{"lead@example.com"}) ||
			!slices.Equal(groups[0].Teams, []string{"team-a", "team-b"}) {
			t.Fatalf("groups[0] = %+v", groups[0])
		}
		if len(groups[1].AdditionalReceivers) != 0 || !slices.Equal(groups[1].Teams, []string{"team-c"}) {
			t.Fatalf("groups[1] = %+v", groups[1])
		}
	})

	t.Run("rejects old list format", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		data := base + `
bestPractice:
  recipients:
    groups:
      - - team-a
        - team-b
`
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Fatal("expected old list-of-lists groups format to fail parsing")
		}
	})
}
