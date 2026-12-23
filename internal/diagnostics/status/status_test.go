package status

import (
	"context"
	"runtime"
	"runtime/debug"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

const mebibyte = 1 << 20

// memoryRow returns the Memory usage row from the full status report.
func memoryRow(t *testing.T, r report, cfg *config.Config) status.Row {
	t.Helper()
	sections := r.Sections(context.Background(), status.Ask{Config: cfg, Depth: status.Full})
	if len(sections) != 1 || sections[0].Name != status.Computer || len(sections[0].Rows) == 0 ||
		sections[0].Rows[0].Label != "Memory usage" {
		t.Fatalf("unexpected full report sections: %+v", sections)
	}
	return sections[0].Rows[0]
}

// set writes value under key in cfg.
func set(t *testing.T, cfg *config.Config, key string, value any) {
	t.Helper()
	if err := cfg.Set(key, value); err != nil {
		t.Fatal(err)
	}
}

// TestTheMemoryRowNamesTheCacheLimit verifies status notes for default, custom, exceeded, and disabled memory monitor states.
func TestTheMemoryRowNamesTheCacheLimit(t *testing.T) {
	cfg := config.New(t.TempDir())
	r := report{diagnostics: diagnostics.New(cfg)}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	before := debug.SetMemoryLimit(512 * mebibyte)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })

	if sections := r.Sections(context.Background(), status.Ask{Config: cfg, Depth: status.Brief}); sections != nil {
		t.Fatalf("expected nil sections for brief report, got %+v", sections)
	}
	row := memoryRow(t, r, cfg)
	if row.Mark != status.Good || !slices.Equal(row.Notes, []string{"Budget source: GOMEMLIMIT."}) {
		t.Fatalf("unexpected default memory row: %+v", row)
	}
	set(t, cfg, diagnosticsconfig.MemoryHigh, 256*mebibyte)
	row = memoryRow(t, r, cfg)
	if row.Mark != status.Good || !slices.Contains(row.Notes,
		"At Cache limit of 256 MB, the memory monitor clears caches and writes a dump.") {
		t.Fatalf("unexpected 256 MiB Cache limit memory row: %+v", row)
	}
	// Retain at least 96 MiB on the live heap across GC.
	set(t, cfg, diagnosticsconfig.MemoryHigh, 64*mebibyte)
	held := make([]byte, 96*mebibyte)
	runtime.GC()
	row = memoryRow(t, r, cfg)
	if row.Mark != status.Warn || !slices.Contains(row.Notes,
		"Above Cache limit of 64 MB, the memory monitor clears caches and writes a dump.") {
		t.Fatalf("unexpected 64 MiB Cache limit memory row: %+v", row)
	}
	runtime.KeepAlive(held)
	set(t, cfg, diagnosticsconfig.Watch, false)
	row = memoryRow(t, r, cfg)
	if row.Mark != status.Off || !slices.Contains(row.Notes,
		"Memory monitor is off, so caches will not be cleared automatically under memory pressure.") {
		t.Fatalf("unexpected monitor-off memory row: %+v", row)
	}
}
