package diagnostics

import (
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
)

const mebibyte = 1 << 20

// watched creates a Diagnostics instance in a temporary directory with GOMEMLIMIT pinned to budget.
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
	if l := d.Levels(); l.Budget != budget || l.From != "GOMEMLIMIT" {
		t.Fatalf("got budget %d from %q, want GOMEMLIMIT %d", l.Budget, l.From, budget)
	}
	return d
}

// setLevel sets Cache limit in the test config.
func setLevel(t *testing.T, d *Diagnostics, level any) {
	t.Helper()
	if err := d.config.Set(diagnosticsconfig.MemoryHigh, level); err != nil {
		t.Fatal(err)
	}
}

// TestLevelsFollowTheSystemWhenNoneIsSet verifies default thresholds (70% high, 88% last) when Cache limit is unset or zero.
func TestLevelsFollowTheSystemWhenNoneIsSet(t *testing.T) {
	d := watched(t, 512*mebibyte)
	for _, written := range []any{nil, 0, "0"} {
		if written != nil {
			setLevel(t, d, written)
		}
		l := d.Levels()
		if l.Set || l.High != int64(float64(l.Budget)*0.70) || l.Last != int64(float64(l.Budget)*0.88) {
			t.Fatalf("value %v: got high=%d last=%d budget=%d set=%t", written, l.High, l.Last, l.Budget, l.Set)
		}
		if l.Warn != min(600*mebibyte, l.High/2) || l.Step != l.Warn/4 {
			t.Fatalf("value %v: got warn=%d step=%d for high=%d", written, l.Warn, l.Step, l.High)
		}
		if got := l.Reached(); got != "70% of the limit" {
			t.Fatalf("value %v: Reached() = %q, want %q", written, got, "70% of the limit")
		}
	}
}

// TestASetLevelMovesHighAndWarn verifies numeric and unit-suffixed Cache limit overrides for High and Warn.
func TestASetLevelMovesHighAndWarn(t *testing.T) {
	d := watched(t, 512*mebibyte)
	system := d.Levels()
	for _, written := range []any{256 * mebibyte, float64(256 * mebibyte), "256 MiB", "256m"} {
		setLevel(t, d, written)
		l := d.Levels()
		if !l.Set || l.High != 256*mebibyte {
			t.Fatalf("value %v: got high=%d set=%t, want %d true", written, l.High, l.Set, 256*mebibyte)
		}
		if l.Warn != 128*mebibyte || l.Step != 32*mebibyte {
			t.Fatalf("value %v: got warn=%d step=%d, want %d %d", written, l.Warn, l.Step, 128*mebibyte, 32*mebibyte)
		}
		if l.Last != system.Last || l.Budget != system.Budget || l.From != system.From {
			t.Fatalf("value %v: got last=%d budget=%d from=%q, want %d %d %q",
				written, l.Last, l.Budget, l.From, system.Last, system.Budget, system.From)
		}
	}
}

// TestASetLevelAboveTheSystemRaisesLast verifies that a Cache limit above system high raises Last proportionally.
func TestASetLevelAboveTheSystemRaisesLast(t *testing.T) {
	d := watched(t, 512*mebibyte)
	system := d.Levels()
	set := int64(2 << 30)
	setLevel(t, d, set)
	l := d.Levels()
	if want := int64(float64(set) * 0.88 / 0.70); !l.Set || l.High != set || l.Last != want || l.Last <= system.Last {
		t.Fatalf("2 GiB Cache limit: got high=%d last=%d, want %d %d (> %d)", l.High, l.Last, set, want, system.Last)
	}
	if l.Warn != 600*mebibyte || l.Step != 150*mebibyte {
		t.Fatalf("2 GiB Cache limit: got warn=%d step=%d, want %d %d", l.Warn, l.Step, 600*mebibyte, 150*mebibyte)
	}
	if l.Budget != system.Budget || l.From != system.From {
		t.Fatalf("2 GiB Cache limit changed budget to %d (%s)", l.Budget, l.From)
	}
}

// TestALevelUnderTheBoundIsNoLevel verifies values below 64 MiB or non-numeric strings are ignored while 64 MiB is accepted.
func TestALevelUnderTheBoundIsNoLevel(t *testing.T) {
	d := watched(t, 512*mebibyte)
	system := d.Levels()
	for _, written := range []any{1, 64*mebibyte - 1, -1, "lots", "4096"} {
		setLevel(t, d, written)
		if l := d.Levels(); l.Set || l.High != system.High || l.Warn != system.Warn || l.Last != system.Last {
			t.Fatalf("invalid value %v: got high=%d warn=%d last=%d set=%t", written, l.High, l.Warn, l.Last, l.Set)
		}
	}
	setLevel(t, d, 64*mebibyte)
	if l := d.Levels(); !l.Set || l.High != 64*mebibyte || l.Warn != 32*mebibyte {
		t.Fatalf("64 MiB Cache limit: got high=%d warn=%d set=%t", l.High, l.Warn, l.Set)
	}
}

// TestReachedNamesTheSetLevel verifies Reached formats custom Cache limit values or falls back to the percentage label.
func TestReachedNamesTheSetLevel(t *testing.T) {
	d := watched(t, 512*mebibyte)
	setLevel(t, d, 256*mebibyte)
	if got := d.Levels().Reached(); got != "Cache limit of 256 MB" {
		t.Fatalf("256 MiB Cache limit: Reached() = %q", got)
	}
	setLevel(t, d, nil)
	if got := d.Levels().Reached(); got != "70% of the limit" {
		t.Fatalf("cleared Cache limit: Reached() = %q", got)
	}
	if got := (Levels{High: 256 * mebibyte}).Reached(); got != "70% of the limit" {
		t.Fatalf("unset Set flag: Reached() = %q", got)
	}
}

// TestTheWatchSaysTheSetLevelItActedAt verifies high-threshold shedding, dumping, user notification, and deduplication.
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
		t.Fatalf("got shed=%v, want [false]", shed)
	}
	dump := d.Newest()
	if dump.Trigger != High || dump.Facts == "" {
		t.Fatalf("unexpected high dump: %+v", dump)
	}
	if len(told) != 1 || !strings.HasPrefix(told[0], "Memory use reached 300 MB live heap (Cache limit of 256 MB). Caches were cleared. ") ||
		!strings.HasSuffix(told[0], "Dump saved to "+dump.Main()+".") {
		t.Fatalf("unexpected notice: %q", told)
	}
	// Do not trigger again while heap remains above High.
	d.look(&w, snapshot{heap: 310 * mebibyte, resident: 410 * mebibyte}, at.Add(time.Second), false)
	if len(shed) != 1 || len(told) != 1 {
		t.Fatalf("monitor re-triggered above High: shed=%v told=%q", shed, told)
	}
}
