package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorconfig "github.com/lotekrelay/icebath/v2/internal/doctor/config"
)

// doctorIn returns the configuration of a settings folder holding the profiles default and work, on default, with a doctor that runs
// checks.
func doctorIn(t *testing.T, checks ...doctor.Check) (*config.Config, *doctor.Doctor) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	dr := doctor.New(cfg)
	dr.Register(doctor.Checks(checks))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, dr
}

// pair is a check with two repairable warnings, one and two, that counts the repairs each one gets.
func pair(repaired map[string]*atomic.Int32) doctor.Check {
	repair := func(key string) func(context.Context) (string, error) {
		return func(context.Context) (string, error) {
			repaired[key].Add(1)
			return "Repaired " + key, nil
		}
	}
	return doctor.Check{Name: "sys.pair", Title: "Pair", Area: doctor.AreaSystem, Order: 1,
		Run: func(context.Context, *config.Config) ([]doctor.Finding, error) {
			return []doctor.Finding{
				{Status: doctor.Warn, Text: "First is off", Key: "one", Repair: repair("one")},
				{Status: doctor.Warn, Text: "Second is off", Key: "two", Repair: repair("two")},
			}, nil
		}}
}

func TestAskedParsesFixAndTargetInEitherOrder(t *testing.T) {
	tests := []struct {
		words   string
		repair  bool
		finding string
		only    []string
		live    bool
		offline bool
	}{
		{"fix", true, "", nil, false, false},
		{"fix models.dev", true, "", []string{"models.dev"}, false, false},
		{"models.dev fix", true, "", []string{"models.dev"}, false, false},
		{"fix models.dev/unreachable", true, "models.dev/unreachable", nil, false, false},
		{"models.dev/unreachable fix", true, "models.dev/unreachable", nil, false, false},
		{"install.command/command --repair", true, "install.command/command", nil, false, false},
		{"models.dev/unreachable", false, "", []string{"models.dev"}, false, false},
		{"--live offline", false, "", nil, true, true},
	}
	for _, tc := range tests {
		got, err := asked(tc.words)
		if err != nil {
			t.Errorf("asked(%q) = %v", tc.words, err)
			continue
		}
		if got.verb != "" || got.ask.Repair != tc.repair || got.ask.Finding != tc.finding || !slices.Equal(got.ask.Only, tc.only) ||
			got.ask.Live != tc.live || got.ask.Offline != tc.offline {
			t.Errorf("asked(%q) = {Repair:%v Finding:%q Only:%v Live:%v Offline:%v}, want {Repair:%v Finding:%q Only:%v Live:%v Offline:%v}",
				tc.words, got.ask.Repair, got.ask.Finding, got.ask.Only, got.ask.Live, got.ask.Offline,
				tc.repair, tc.finding, tc.only, tc.live, tc.offline)
		}
	}
	for line, want := range map[string]request{
		"all list":                {every: true, listing: true},
		"--all checks":            {every: true, listing: true},
		"help":                    {verb: "help"},
		"dismiss sys.pair/one":    {verb: "dismiss", ref: "sys.pair/one"},
		"restore sys.pair/one":    {verb: "restore", ref: "sys.pair/one"},
		"RESTORE models.dev/down": {verb: "restore", ref: "models.dev/down"},
	} {
		got, err := asked(line)
		if err != nil || got.verb != want.verb || got.ref != want.ref || got.every != want.every || got.listing != want.listing {
			t.Errorf("asked(%q) = %+v, %v, want %+v", line, got, err, want)
		}
	}
	for _, line := range []string{"dismiss", "dismiss a/b c/d", "restore", "fix a/b c/d", "fix a/b models"} {
		if got, err := asked(line); err == nil {
			t.Errorf("asked(%q) = %+v, want a usage refusal", line, got)
		}
	}
}

// TestVerbsDismissRestoreAndRepairOneFinding verifies /doctor dismiss, restore and fix <finding>: a dismissed finding is stored and
// counted as dismissed, a restore counts it again, a malformed or unknown finding is refused, and fix with one finding repairs that
// finding alone.
func TestVerbsDismissRestoreAndRepairOneFinding(t *testing.T) {
	repaired := map[string]*atomic.Int32{"one": {}, "two": {}}
	cfg, dr := doctorIn(t, pair(repaired))
	v := &Verbs{doctor: dr}
	ctx := t.Context()

	said, err := v.Run(ctx, cfg, "dismiss sys.pair/one")
	if err != nil || said != "Dismissed sys.pair/one. Undo with /doctor restore sys.pair/one." {
		t.Fatalf("/doctor dismiss sys.pair/one = %q, %v", said, err)
	}
	if !slices.Contains(cfg.GetStringSlice(doctorconfig.Dismissed), "sys.pair/one") {
		t.Fatalf("dismissed = %q, want sys.pair/one stored", cfg.GetStringSlice(doctorconfig.Dismissed))
	}
	report, err := v.Run(ctx, cfg, "sys.pair")
	if err != nil || !strings.Contains(report, "1 warning") || !strings.Contains(report, "1 dismissed") ||
		strings.Contains(report, "First is off") {
		t.Fatalf("/doctor sys.pair after dismissing one = %q, %v, want one warning and one dismissed finding hidden", report, err)
	}
	every, err := v.Run(ctx, cfg, "sys.pair all")
	if err != nil || !strings.Contains(every, "First is off") || !strings.Contains(every, "dismissed") {
		t.Fatalf("/doctor sys.pair all = %q, %v, want the dismissed finding shown as dismissed", every, err)
	}
	for _, line := range []string{"dismiss sys.pair", "dismiss sys.pair/", "dismiss nothing.here/at-all", "restore sys.pair/two"} {
		if said, err := v.Run(ctx, cfg, line); err == nil {
			t.Errorf("/doctor %s = %q, want a refusal", line, said)
		}
	}
	if said, err := v.Run(ctx, cfg, "restore sys.pair/one"); err != nil || said != "Restored sys.pair/one." {
		t.Fatalf("/doctor restore sys.pair/one = %q, %v", said, err)
	}
	if slices.Contains(cfg.GetStringSlice(doctorconfig.Dismissed), "sys.pair/one") {
		t.Fatalf("dismissed = %q after the restore, want sys.pair/one gone", cfg.GetStringSlice(doctorconfig.Dismissed))
	}

	fixed, err := v.Run(ctx, cfg, "fix sys.pair/two")
	if err != nil || !strings.Contains(fixed, "repaired. Repaired two.") {
		t.Fatalf("/doctor fix sys.pair/two = %q, %v, want the repair said", fixed, err)
	}
	if repaired["one"].Load() != 0 || repaired["two"].Load() != 1 {
		t.Fatalf("repairs = one %d, two %d, want only two repaired once", repaired["one"].Load(), repaired["two"].Load())
	}
	if said, err := v.Run(ctx, cfg, "fix sys.pair/one sys.pair/two"); err == nil {
		t.Fatalf("/doctor fix with two findings = %q, want a usage refusal", said)
	}
	if said, err := v.Run(ctx, cfg, "nosuch"); err == nil || !strings.Contains(err.Error(), "No doctor check matches") {
		t.Fatalf("/doctor nosuch = %q, %v, want the unknown filter refused", said, err)
	}
	if listed, err := v.Run(ctx, cfg, "list sys"); err != nil || !strings.Contains(listed, "`sys.pair`") {
		t.Fatalf("/doctor list sys = %q, %v, want the check listed", listed, err)
	}
}
