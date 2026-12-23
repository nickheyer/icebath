package approvals

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

// TestSessionChoicesTakeTheTitlesOfTheModeSetting verifies that the modes a session may take carry the titles the options of the
// approvals.mode setting give them, the capitalized value for an option without a title, and the sentence of what each does for the
// session, strictest first after following the profile, and that a managed pin leaves out every mode that asks less than it.
func TestSessionChoicesTakeTheTitlesOfTheModeSetting(t *testing.T) {
	for _, c := range []struct {
		name, managed string
		want          []string
	}{
		{"pinned to smart", "approvals:\n  mode: smart\n", []string{"Same as profile", "Ask each time", "Reviewed"}},
		{"pinned to manual", "approvals:\n  mode: manual\n", []string{"Same as profile", "Ask each time"}},
		{"not pinned", "", []string{"Same as profile", "Ask each time", "Reviewed", "Off"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			managed := filepath.Join(dir, "managed")
			if c.managed != "" {
				if err := os.MkdirAll(managed, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(managed, "config.yaml"), []byte(c.managed), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv(config.ManagedDirEnv, managed)
			t.Setenv(config.ManagedSystemEnv, "")
			cfg := config.New(dir)
			t.Cleanup(func() { cfg.Close() })
			cfg.Register(config.Sections{{Key: approvalsconfig.Key, Title: "Approvals", Settings: []config.Setting{
				{Key: approvalsconfig.Mode, Title: "Mode", Default: approvalsconfig.Smart, Options: config.Options(
					config.Option{Value: approvalsconfig.Manual, Title: "Ask each time"},
					config.Option{Value: approvalsconfig.Smart, Title: "Reviewed"},
					config.Option{Value: approvalsconfig.Off},
				)},
			}}})
			if err := cfg.Load(); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Use("default"); err != nil {
				t.Fatal(err)
			}
			var titles []string
			for _, choice := range (&Approvals{}).SessionChoices(cfg) {
				titles = append(titles, choice.Title)
				if choice.About != sessionAbouts[choice.Value] {
					t.Errorf("the choice %q says %q, want %q", choice.Value, choice.About, sessionAbouts[choice.Value])
				}
			}
			if !slices.Equal(titles, c.want) {
				t.Errorf("session choices = %q, want %q", titles, c.want)
			}
		})
	}
}
