package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
)

// Verify board settings formatting preserves raw env-var references like ${NAME} rather than expanded values.
func TestTheBoardSettingsAreSaidAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	kanbanconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_WORKER", "unexpanded-worker")
	t.Setenv("ICEBATH_TEST_EVERY", "90s")
	for key, value := range map[string]any{kanbanconfig.Profiles: []any{"${ICEBATH_TEST_WORKER}"},
		kanbanconfig.Interval: "${ICEBATH_TEST_EVERY}", kanbanconfig.DefaultAssignee: "${ICEBATH_TEST_WORKER}"} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	v := &Verbs{config: cfg}
	if got := v.allowed(); got != "${ICEBATH_TEST_WORKER}" {
		t.Errorf("allowed() = %q, want ${ICEBATH_TEST_WORKER}", got)
	}
	if got := v.said(kanbanconfig.Interval); got != "${ICEBATH_TEST_EVERY}" {
		t.Errorf("said(Interval) = %q, want ${ICEBATH_TEST_EVERY}", got)
	}
	// Verify runtime GetString still resolves the env var.
	if got := cfg.GetString(kanbanconfig.DefaultAssignee); got != "unexpanded-worker" {
		t.Errorf("GetString(DefaultAssignee) = %q, want unexpanded-worker", got)
	}
	if err := cfg.Set(kanbanconfig.Interval, "2m"); err != nil {
		t.Fatal(err)
	}
	if got := v.said(kanbanconfig.Interval); got == "" || got == "${ICEBATH_TEST_EVERY}" {
		t.Errorf("said(Interval) after literal update = %q", got)
	}
}
