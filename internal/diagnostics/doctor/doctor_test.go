package doctor

import (
	"context"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
)

// Bytes in a mebibyte, the unit the levels of these tests are written in
const mebibyte = 1 << 20

// Checks of diagnostics on settings of their own in a temporary folder, with the memory limit of the Go runtime at 512 MiB, so the budget
// is that limit on every computer with that much memory. The limit the process had is put back as the test ends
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

// Writes the value under the key to the settings file
func set(t *testing.T, cfg *config.Config, key string, value any) {
	t.Helper()
	if err := cfg.Set(key, value); err != nil {
		t.Fatal(err)
	}
}

// The findings of the memory check by their names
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

// A Cache limit whose last level lies past the budget is found while Memory monitor is on, and its repair removes it. One whose last level
// fits the budget is not found
func TestACacheLimitPastTheBudgetIsFound(t *testing.T) {
	c, cfg := checked(t)
	// The last level of a 400 MiB Cache limit is about 503 MiB, inside the budget of 512 MiB
	set(t, cfg, diagnosticsconfig.MemoryHigh, 400*mebibyte)
	if finding, ok := found(t, c, cfg)["level"]; ok {
		t.Fatalf("a Cache limit whose last level fits the budget was found: %+v", finding)
	}
	// The last level of a 448 MiB Cache limit is about 563 MiB
	set(t, cfg, diagnosticsconfig.MemoryHigh, 448*mebibyte)
	finding, ok := found(t, c, cfg)["level"]
	if !ok || finding.Status != doctor.Warn || finding.Text != "Cache limit is too high for the memory limit" ||
		finding.Detail != "448 MB set, 512 MB limit" || finding.Fix == "" || finding.Repair == nil {
		t.Fatalf("a Cache limit whose last level lies past the budget was found as %+v, found %t", finding, ok)
	}
	said, err := finding.Repair(context.Background())
	if err != nil || said != "Cache limit is removed, so the memory watch acts at 70% of the limit again." {
		t.Fatalf("the repair said %q, %v", said, err)
	}
	if cfg.Holds(diagnosticsconfig.MemoryHigh) || c.diagnostics.Levels().Set {
		t.Fatal("the repair left Cache limit in the settings")
	}
	if finding, ok := found(t, c, cfg)["level"]; ok {
		t.Fatalf("Cache limit was found too high after its repair: %+v", finding)
	}
	// With Memory monitor off the level acts at nothing, and the monitor being off is what is found
	set(t, cfg, diagnosticsconfig.MemoryHigh, 448*mebibyte)
	set(t, cfg, diagnosticsconfig.Watch, false)
	named := found(t, c, cfg)
	if _, ok := named["level"]; ok {
		t.Fatal("Cache limit was found too high while Memory monitor is off")
	}
	off, ok := named["watch"]
	if !ok || off.Text != "Memory monitor is off" || off.Repair == nil {
		t.Fatalf("Memory monitor being off was found as %+v, found %t", off, ok)
	}
	if said, err := off.Repair(context.Background()); err != nil || said != "Memory monitor is on." {
		t.Fatalf("turning Memory monitor on said %q, %v", said, err)
	}
	if _, ok := found(t, c, cfg)["level"]; !ok {
		t.Fatal("Cache limit was not found too high once Memory monitor is on again")
	}
}

// Memory use over a Cache limit is said to be above that Cache limit, and the same heap is well within the limit with none set
func TestMemoryAboveTheCacheLimitIsNamedByIt(t *testing.T) {
	c, cfg := checked(t)
	set(t, cfg, diagnosticsconfig.MemoryHigh, 64*mebibyte)
	// A live heap of 96 MiB at least, which the collection that follows finds live
	held := make([]byte, 96*mebibyte)
	runtime.GC()
	high, ok := found(t, c, cfg)["high"]
	if !ok || high.Status != doctor.Warn || high.Text != "Memory use is above the Cache limit of 64 MB" {
		t.Fatalf("memory use above a Cache limit of 64 MiB was found as %+v, found %t", high, ok)
	}
	set(t, cfg, diagnosticsconfig.MemoryHigh, nil)
	if high, ok := found(t, c, cfg)["high"]; ok {
		t.Fatalf("a live heap of 96 MiB was found above 70%% of a 512 MiB limit: %+v", high)
	}
	runtime.KeepAlive(held)
}
