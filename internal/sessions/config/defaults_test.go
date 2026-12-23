package config_test

import (
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
)

// Verify that interrupted replies remain eligible for recovery longer than the default run idle timeout.
func TestResumeWithinOutlastsTheIdleLimit(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	sessionsconfig.Register(cfg, func() []config.Option { return nil })
	runnerconfig.Register(cfg)
	_, fresh, ok := cfg.Setting(sessionsconfig.AutoContinueFreshness)
	if !ok {
		t.Fatal("Resume within setting not found")
	}
	_, idle, ok := cfg.Setting(runnerconfig.Idle)
	if !ok {
		t.Fatal("runner idle limit setting not found")
	}
	within, waits := fresh.Default.(time.Duration), idle.Default.(time.Duration)
	if within != sessionsconfig.FreshnessDefault {
		t.Fatalf("Resume within default = %v, want FreshnessDefault (%v)", fresh.Default, sessionsconfig.FreshnessDefault)
	}
	if within != time.Hour {
		t.Fatalf("Resume within default = %v, want 1h", fresh.Default)
	}
	if within <= waits {
		t.Fatalf("Resume within default (%v) must exceed runner idle limit (%v)", within, waits)
	}
}
