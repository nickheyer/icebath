package status

import (
	"context"
	"runtime"
	"runtime/debug"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Bytes in a mebibyte, the unit the levels of these tests are written in
const mebibyte = 1 << 20

// The memory row of the full report, the first row of its one section
func memoryRow(t *testing.T, r report, cfg *config.Config) status.Row {
	t.Helper()
	sections := r.Sections(context.Background(), status.Ask{Config: cfg, Depth: status.Full})
	if len(sections) != 1 || sections[0].Name != status.Computer || len(sections[0].Rows) == 0 ||
		sections[0].Rows[0].Label != "Memory usage" {
		t.Fatalf("the full report is %+v", sections)
	}
	return sections[0].Rows[0]
}

// Writes the value under the key to the settings file
func set(t *testing.T, cfg *config.Config, key string, value any) {
	t.Helper()
	if err := cfg.Set(key, value); err != nil {
		t.Fatal(err)
	}
}

// The memory row says the level the watch acts at by the Cache limit when one is set, whether the heap is under it or above it, says
// nothing more with none set and a heap well under 70%, and says the monitor is off when it is. The brief report has no rows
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
		t.Fatalf("the brief report holds %+v", sections)
	}
	row := memoryRow(t, r, cfg)
	if row.Mark != status.Good || !slices.Equal(row.Notes, []string{"Budget source: the Go memory limit, GOMEMLIMIT."}) {
		t.Fatalf("with no Cache limit the memory row is %+v", row)
	}
	set(t, cfg, diagnosticsconfig.MemoryHigh, 256*mebibyte)
	row = memoryRow(t, r, cfg)
	if row.Mark != status.Good || !slices.Contains(row.Notes,
		"At the Cache limit of 256 MB, the memory watch clears caches and writes a dump.") {
		t.Fatalf("with a Cache limit of 256 MiB the memory row is %+v", row)
	}
	// A live heap of 96 MiB at least, which the collection that follows finds live
	set(t, cfg, diagnosticsconfig.MemoryHigh, 64*mebibyte)
	held := make([]byte, 96*mebibyte)
	runtime.GC()
	row = memoryRow(t, r, cfg)
	if row.Mark != status.Warn || !slices.Contains(row.Notes,
		"Above the Cache limit of 64 MB, the memory watch clears caches and writes a dump.") {
		t.Fatalf("above a Cache limit of 64 MiB the memory row is %+v", row)
	}
	runtime.KeepAlive(held)
	set(t, cfg, diagnosticsconfig.Watch, false)
	row = memoryRow(t, r, cfg)
	if row.Mark != status.Off || !slices.Contains(row.Notes,
		"Memory monitor is off, so nothing acts as the memory nears what icebath may use.") {
		t.Fatalf("with Memory monitor off the memory row is %+v", row)
	}
}
