package diagnostics

import (
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
)

// Bytes in a mebibyte, the unit the levels of these tests are written in
const mebibyte = 1 << 20

// Diagnostics on settings of their own in a temporary folder, with the memory limit of the Go runtime at budget, so the levels come from
// that limit on every computer with that much memory. The limit the process had is put back as the test ends
func watched(t *testing.T, budget int64) *Diagnostics {
	t.Helper()
	cfg := config.New(t.TempDir())
	diagnosticsconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	before := debug.SetMemoryLimit(budget)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	d := &Diagnostics{config: cfg, started: time.Now()}
	if l := d.Levels(); l.Budget != budget || l.From != "the Go memory limit, GOMEMLIMIT" {
		t.Fatalf("the budget is %d from %s, not the Go memory limit of %d", l.Budget, l.From, budget)
	}
	return d
}

// Writes Cache limit to the settings file as a user's file holds it
func setLevel(t *testing.T, d *Diagnostics, level any) {
	t.Helper()
	if err := d.config.Set(diagnosticsconfig.MemoryHigh, level); err != nil {
		t.Fatal(err)
	}
}

// With no Cache limit the watch acts at shares of the budget: caches go at 70% of it, the process ends at 88%, and fast growth is warned
// of from half the high level up to the floor. A 0 written in the file is no Cache limit either
func TestLevelsFollowTheSystemWhenNoneIsSet(t *testing.T) {
	d := watched(t, 512*mebibyte)
	for _, written := range []any{nil, 0, "0"} {
		if written != nil {
			setLevel(t, d, written)
		}
		l := d.Levels()
		if l.Set || l.High != int64(float64(l.Budget)*0.70) || l.Last != int64(float64(l.Budget)*0.88) {
			t.Fatalf("with %v written the levels are high %d and last %d of a %d budget, set %t", written, l.High, l.Last, l.Budget, l.Set)
		}
		if l.Warn != min(600*mebibyte, l.High/2) || l.Step != l.Warn/4 {
			t.Fatalf("with %v written fast growth is warned of from %d by steps of %d, for a high level of %d", written, l.Warn, l.Step,
				l.High)
		}
		if got := l.Reached(); got != "70% of the limit" {
			t.Fatalf("with %v written the high level reads %q", written, got)
		}
	}
}

// A Cache limit is the high level, as a number, a whole float or a size with its unit, and the warning follows it at half of it. The
// process still ends at the system's last level, and the budget and what says so stay the system's
func TestASetLevelMovesHighAndWarn(t *testing.T) {
	d := watched(t, 512*mebibyte)
	system := d.Levels()
	for _, written := range []any{256 * mebibyte, float64(256 * mebibyte), "256 MiB", "256m"} {
		setLevel(t, d, written)
		l := d.Levels()
		if !l.Set || l.High != 256*mebibyte {
			t.Fatalf("a Cache limit written as %v reads as the high level %d, set %t", written, l.High, l.Set)
		}
		if l.Warn != 128*mebibyte || l.Step != 32*mebibyte {
			t.Fatalf("a Cache limit written as %v warns of fast growth from %d by steps of %d, not from half of it by a quarter of that",
				written, l.Warn, l.Step)
		}
		if l.Last != system.Last || l.Budget != system.Budget || l.From != system.From {
			t.Fatalf("a Cache limit under the system's high level put the last level at %d and the budget at %d from %s, the system's "+
				"being %d and %d from %s", l.Last, l.Budget, l.From, system.Last, system.Budget, system.From)
		}
	}
}

// A Cache limit above the system's high level raises the last level to stay the usual ratio above it, so the process never ends before
// caches went, and the warning stops at its floor
func TestASetLevelAboveTheSystemRaisesLast(t *testing.T) {
	d := watched(t, 512*mebibyte)
	system := d.Levels()
	set := int64(2 << 30)
	setLevel(t, d, set)
	l := d.Levels()
	if want := int64(float64(set) * 0.88 / 0.70); !l.Set || l.High != set || l.Last != want || l.Last <= system.Last {
		t.Fatalf("a Cache limit of 2 GiB put the high level at %d and the last at %d, want %d and %d above the system's %d", l.High,
			l.Last, set, want, system.Last)
	}
	if l.Warn != 600*mebibyte || l.Step != 150*mebibyte {
		t.Fatalf("a Cache limit of 2 GiB warns of fast growth from %d by steps of %d, not from the floor of 600 MiB", l.Warn, l.Step)
	}
	if l.Budget != system.Budget || l.From != system.From {
		t.Fatalf("a Cache limit moved the budget to %d from %s", l.Budget, l.From)
	}
}

// A Cache limit under 64 MiB, below zero or no number at all is no Cache limit, as a number outside its bounds reads the default, while
// 64 MiB is one
func TestALevelUnderTheBoundIsNoLevel(t *testing.T) {
	d := watched(t, 512*mebibyte)
	system := d.Levels()
	for _, written := range []any{1, 64*mebibyte - 1, -1, "lots", "4096"} {
		setLevel(t, d, written)
		if l := d.Levels(); l.Set || l.High != system.High || l.Warn != system.Warn || l.Last != system.Last {
			t.Fatalf("a Cache limit written as %v moved the levels to high %d, warn %d and last %d, set %t", written, l.High, l.Warn,
				l.Last, l.Set)
		}
	}
	setLevel(t, d, 64*mebibyte)
	if l := d.Levels(); !l.Set || l.High != 64*mebibyte || l.Warn != 32*mebibyte {
		t.Fatalf("a Cache limit of 64 MiB reads as the high level %d and warning %d, set %t", l.High, l.Warn, l.Set)
	}
}

// The high level is named by the Cache limit set, and by its share of the limit otherwise
func TestReachedNamesTheSetLevel(t *testing.T) {
	d := watched(t, 512*mebibyte)
	setLevel(t, d, 256*mebibyte)
	if got := d.Levels().Reached(); got != "the Cache limit of 256 MB" {
		t.Fatalf("a Cache limit of 256 MiB reads %q", got)
	}
	setLevel(t, d, nil)
	if got := d.Levels().Reached(); got != "70% of the limit" {
		t.Fatalf("with Cache limit removed the high level reads %q", got)
	}
	if got := (Levels{High: 256 * mebibyte}).Reached(); got != "70% of the limit" {
		t.Fatalf("levels with no Cache limit read %q", got)
	}
}

// At a Cache limit the watch lets go of the least used caches once, writes a dump of the high level and tells the user the level by the
// Cache limit, and it acts again only after the heap went under it
func TestTheWatchSaysTheSetLevelItActedAt(t *testing.T) {
	d := watched(t, 512*mebibyte)
	setLevel(t, d, 256*mebibyte)
	var told []string
	d.Telling(func(_, text string) { told = append(told, text) })
	var shed []bool
	d.Shedding(func(all bool) { shed = append(shed, all) })
	w := watching{last: -1, acted: map[Trigger]bool{}}
	at := time.Now()
	d.look(&w, snapshot{heap: 300 * mebibyte, resident: 400 * mebibyte}, at, false)
	if len(shed) != 1 || shed[0] {
		t.Fatalf("caches were let go of as %v, not once for the high level", shed)
	}
	dump := d.Newest()
	if dump.Trigger != High || dump.Facts == "" {
		t.Fatalf("the dump of the high level is %+v", dump)
	}
	if len(told) != 1 || !strings.HasPrefix(told[0], "Memory use reached 300 MB of live heap, the Cache limit of 256 MB, so caches were "+
		"cleared. ") || !strings.HasSuffix(told[0], "The dump is "+dump.Main()+".") {
		t.Fatalf("the user was told %q", told)
	}
	// Above the level again, nothing more happens until the heap went under it
	d.look(&w, snapshot{heap: 310 * mebibyte, resident: 410 * mebibyte}, at.Add(time.Second), false)
	if len(shed) != 1 || len(told) != 1 {
		t.Fatalf("the watch acted again above a level it acted at: caches %v, told %q", shed, told)
	}
}
