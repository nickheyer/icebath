package config_test

import (
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
)

// A reply a stop cut short is resumed by default for an hour, longer than a run may go by default without its reply moving, so a long reply
// is still taken up again after the stop
func TestResumeWithinOutlastsTheIdleLimit(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	sessionsconfig.Register(cfg, func() []config.Option { return nil })
	runnerconfig.Register(cfg)
	_, fresh, ok := cfg.Setting(sessionsconfig.AutoContinueFreshness)
	if !ok {
		t.Fatal("Resume within is not a setting")
	}
	_, idle, ok := cfg.Setting(runnerconfig.Idle)
	if !ok {
		t.Fatal("the idle limit of a run is not a setting")
	}
	within, waits := fresh.Default.(time.Duration), idle.Default.(time.Duration)
	if within != sessionsconfig.FreshnessDefault {
		t.Fatalf("Resume within is %v by default, not the %v every reader of the default falls back to", fresh.Default, sessionsconfig.FreshnessDefault)
	}
	if within != time.Hour {
		t.Fatalf("Resume within is %v by default, want an hour", fresh.Default)
	}
	if within <= waits {
		t.Fatalf("Resume within is %v by default, not longer than the %v a run may go without its reply moving", within, waits)
	}
}
