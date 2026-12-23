package server

import (
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	loopsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/config"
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

// Verify that parseLoop reads the interval, prompt, and flags wherever they appear, that parseHeartbeat reads a worded interval, that
// completed finds the marker only on its own line, and that digest ignores times, dates, durations, case, and spacing.
func TestLoopWordsAreParsed(t *testing.T) {
	got, err := parseLoop("5m check the deploy --times 3 --later --until it is green")
	if want := (LoopSpec{Interval: 5 * time.Minute, Prompt: "check the deploy", Times: 3, Until: "it is green", Later: true}); err != nil ||
		got.Interval != want.Interval || got.Prompt != want.Prompt || got.Times != want.Times || got.Until != want.Until ||
		got.Later != want.Later || got.Forever {
		t.Errorf("parseLoop = %+v, %v, want %+v", got, err, want)
	}
	if got, err := parseLoop("every 10m --forever /recap"); err != nil || got.Interval != 10*time.Minute || got.Prompt != "/recap" || !got.Forever {
		t.Errorf("parseLoop with every and --forever = %+v, %v", got, err)
	}
	for _, text := range []string{"", "--times 0 check", "5m --later", "--forever"} {
		if got, err := parseLoop(text); err == nil {
			t.Errorf("parseLoop(%q) = %+v, want an error", text, got)
		}
	}
	if interval, prompt, err := parseHeartbeat("every 90 minutes check CI"); err != nil || interval != 90*time.Minute || prompt != "check CI" {
		t.Errorf("parseHeartbeat = %v, %q, %v, want 1h30m0s and check CI", interval, prompt, err)
	}
	if _, _, err := parseHeartbeat("90 check CI"); err == nil {
		t.Errorf("parseHeartbeat with a bare number succeeded, want an error")
	}
	if !completed("Done.\n  LOOP_COMPLETE.  \n") || !completed("loop_complete") || completed("not LOOP_COMPLETE yet") {
		t.Errorf("completed read the marker wrongly")
	}
	if digest("Ran at 10:42:07 on 2026-01-05, took 3.5 seconds") != digest("ran  at 9:15 on 2027-12-31, took 12 s") ||
		digest("all green") == digest("all red") {
		t.Errorf("digest kept a time, date, or duration, or merged distinct replies")
	}
}
