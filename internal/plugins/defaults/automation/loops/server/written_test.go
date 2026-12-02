package server

import (
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	loopsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/config"
)

// What a loop says of its settings is what the settings write when they name a variable, while the loop runs on what the variable holds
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
		t.Fatalf("the loop waits %v", got)
	}
	if got := writtenOr(cfg, loopsconfig.Floor, "5 minutes"); got != "${ICEBATH_TEST_FLOOR}" {
		t.Fatalf("the wait is said as %q", got)
	}
	if got := writtenOr(cfg, loopsconfig.MaxTicks, "no limit"); got != "no limit" {
		t.Fatalf("a setting written as it is is said as %q", got)
	}
}
