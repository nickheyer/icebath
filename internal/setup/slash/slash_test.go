package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
)

// TestTestReportsTheCheckWhenSavingItFails verifies that /setup test tells what the check found even when its result could not be saved.
func TestTestReportsTheCheckWhenSavingItFails(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("ICEBATH_HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	st := setup.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	st.Register(setup.Steps{{
		Step: firstrun.Step{ID: "check", Title: "Check", Order: 10},
		Prove: func(context.Context, *config.Config, setup.Caller) (setup.Proof, error) {
			return setup.Proof{Worked: true, Said: "The model replied."}, nil
		},
	}})
	// A folder where the progress file belongs makes saving the result fail.
	if err := os.MkdirAll(filepath.Join(cfg.ProfileDir(cfg.Profile()), setup.File), 0o700); err != nil {
		t.Fatal(err)
	}
	said, err := commands{setup: st}.answer(context.Background(), &slash.Call{Argument: "test check", Platform: "tui", Config: cfg})
	if err == nil {
		t.Fatalf("/setup test = %q with no error, want the save failure reported", said)
	}
	if !strings.Contains(err.Error(), "The check passed. The model replied.") || !strings.Contains(err.Error(), "setup progress") {
		t.Fatalf("/setup test error = %q, want the check's outcome and the save failure", err)
	}
}
