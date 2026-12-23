package doctor

import (
	"context"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
)

const mebibyte = 1 << 20

// checked creates diagnostics checks in a temporary directory with GOMEMLIMIT pinned to 512 MiB.
func checked(t *testing.T) (checks, *config.Config) {
	t.Helper()
	cfg := config.New(t.TempDir())
	di := diagnostics.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	before := debug.SetMemoryLimit(512 * mebibyte)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	return checks{diagnostics: di}, cfg
}

// set writes value under key in cfg.
func set(t *testing.T, cfg *config.Config, key string, value any) {
	t.Helper()
	if err := cfg.Set(key, value); err != nil {
		t.Fatal(err)
	}
}

// found runs c.memory and indexes the returned findings by name.
func found(t *testing.T, c checks, cfg *config.Config) map[string]doctor.Finding {
	t.Helper()
	findings, err := c.memory(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	named := map[string]doctor.Finding{}
	for _, finding := range findings {
		named[finding.Named()] = finding
	}
	return named
}

// TestACacheLimitPastTheBudgetIsFound verifies oversized Cache limit detection and repair while Memory monitor is enabled.
func TestACacheLimitPastTheBudgetIsFound(t *testing.T) {
	c, cfg := checked(t)
	// A 400 MiB Cache limit puts Last at ~503 MiB, within the 512 MiB budget.
	set(t, cfg, diagnosticsconfig.MemoryHigh, 400*mebibyte)
	if finding, ok := found(t, c, cfg)["level"]; ok {
		t.Fatalf("unexpected level finding for 400 MiB Cache limit: %+v", finding)
	}
	// A 448 MiB Cache limit puts Last at ~563 MiB, past the 512 MiB budget.
	set(t, cfg, diagnosticsconfig.MemoryHigh, 448*mebibyte)
	finding, ok := found(t, c, cfg)["level"]
	if !ok || finding.Status != doctor.Warn || finding.Text != "Cache limit is too high for the memory limit" ||
		finding.Detail != "448 MB set, 512 MB limit" || finding.Fix == "" || finding.Repair == nil {
		t.Fatalf("unexpected level finding: %+v (found=%t)", finding, ok)
	}
	said, err := finding.Repair(context.Background())
	if err != nil || said != "Cleared Cache limit. Memory monitor now triggers at 70% of the limit." {
		t.Fatalf("unexpected repair output: %q, %v", said, err)
	}
	if cfg.Holds(diagnosticsconfig.MemoryHigh) || c.diagnostics.Levels().Set {
		t.Fatal("repair left Cache limit set in config")
	}
	if finding, ok := found(t, c, cfg)["level"]; ok {
		t.Fatalf("level finding persisted after repair: %+v", finding)
	}
	// When Memory monitor is disabled, report the disabled monitor rather than Cache limit.
	set(t, cfg, diagnosticsconfig.MemoryHigh, 448*mebibyte)
	set(t, cfg, diagnosticsconfig.Watch, false)
	named := found(t, c, cfg)
	if _, ok := named["level"]; ok {
		t.Fatal("unexpected level finding while Memory monitor is off")
	}
	off, ok := named["watch"]
	if !ok || off.Text != "Memory monitor is off" || off.Repair == nil {
		t.Fatalf("unexpected watch finding: %+v (found=%t)", off, ok)
	}
	if said, err := off.Repair(context.Background()); err != nil || said != "Enabled Memory monitor." {
		t.Fatalf("unexpected watch repair output: %q, %v", said, err)
	}
	if _, ok := found(t, c, cfg)["level"]; !ok {
		t.Fatal("expected level finding once Memory monitor is re-enabled")
	}
}

// TestMemoryAboveTheCacheLimitIsNamedByIt verifies the high-memory finding references a custom Cache limit.
func TestMemoryAboveTheCacheLimitIsNamedByIt(t *testing.T) {
	c, cfg := checked(t)
	set(t, cfg, diagnosticsconfig.MemoryHigh, 64*mebibyte)
	// Retain at least 96 MiB on the live heap across GC.
	held := make([]byte, 96*mebibyte)
	runtime.GC()
	high, ok := found(t, c, cfg)["high"]
	if !ok || high.Status != doctor.Warn || high.Text != "Memory use exceeds Cache limit of 64 MB" {
		t.Fatalf("unexpected high finding: %+v (found=%t)", high, ok)
	}
	set(t, cfg, diagnosticsconfig.MemoryHigh, nil)
	if high, ok := found(t, c, cfg)["high"]; ok {
		t.Fatalf("unexpected high finding for 96 MiB heap under 512 MiB limit: %+v", high)
	}
	runtime.KeepAlive(held)
}
