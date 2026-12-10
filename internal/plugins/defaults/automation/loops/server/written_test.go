package server

import (
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	loopsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/config"
)

// Verify that writtenOr returns the raw ${VAR} reference while GetDuration resolves the env var.
func TestLoopSettingsAreSaidAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: loopsconfig.Key, Title: "Loops", Settings: []config.Setting{
		{Key: loopsconfig.Floor, Title: "Shortest wait", Default: time.Minute},
		{Key: loopsconfig.MaxTicks, Title: "Wakeups", Default: 0},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_FLOOR", "5m")
	if err := cfg.Set(loopsconfig.Floor, "${ICEBATH_TEST_FLOOR}"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetDuration(loopsconfig.Floor); got != 5*time.Minute {
		t.Fatalf("resolved duration = %v, want 5m", got)
	}
	if got := writtenOr(cfg, loopsconfig.Floor, "5 minutes"); got != "${ICEBATH_TEST_FLOOR}" {
		t.Fatalf("writtenOr(floor) = %q, want ${ICEBATH_TEST_FLOOR}", got)
	}
	if got := writtenOr(cfg, loopsconfig.MaxTicks, "no limit"); got != "no limit" {
		t.Fatalf("writtenOr(max_ticks) = %q, want \"no limit\"", got)
	}
}
