package doctor

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	doctorconfig "github.com/lotekrelay/icebath/v2/internal/doctor/config"
)

// planned returns the names of checks, in order.
func planned(checks []Check) []string {
	var names []string
	for _, check := range checks {
		names = append(names, check.Name)
	}
	return names
}

// TestPickSelectsByAreaNamePrefixAndFinding verifies the filters every run goes through: an area, a check name and the start of a check
// name select checks, a filter that matches nothing is refused with the areas, a finding selects its check alone, a live check runs only
// when asked or named, and offline leaves out the checks that reach the network unless they are named.
func TestPickSelectsByAreaNamePrefixAndFinding(t *testing.T) {
	run := func(context.Context, *config.Config) ([]Finding, error) { return nil, nil }
	all := []Check{
		{Name: "sessions.store", Title: "Store", Area: AreaStorage, Order: 2, Run: run},
		{Name: "sessions.index", Title: "Index", Area: AreaStorage, Order: 1, Run: run},
		{Name: "models.dev", Title: "Model details", Area: AreaModels, Reach: Online, Run: run},
		{Name: "models.reply", Title: "Reply", Area: AreaModels, Reach: Live, Run: run},
	}
	for _, tc := range []struct {
		ask  Ask
		want []string
	}{
		{Ask{}, []string{"sessions.index", "sessions.store", "models.dev"}},
		{Ask{Only: []string{"storage"}}, []string{"sessions.index", "sessions.store"}},
		{Ask{Only: []string{"Folders and stores"}}, []string{"sessions.index", "sessions.store"}},
		{Ask{Only: []string{"sessions"}}, []string{"sessions.index", "sessions.store"}},
		{Ask{Only: []string{"sessions.store"}}, []string{"sessions.store"}},
		{Ask{Live: true}, []string{"sessions.index", "sessions.store", "models.dev", "models.reply"}},
		{Ask{Only: []string{"models.reply"}}, []string{"models.reply"}},
		{Ask{Offline: true}, []string{"sessions.index", "sessions.store"}},
		{Ask{Offline: true, Only: []string{"models.dev"}}, []string{"models.dev"}},
		{Ask{Finding: "models.dev/unreachable"}, []string{"models.dev"}},
	} {
		got, err := Pick(all, tc.ask)
		if err != nil || !slices.Equal(planned(got), tc.want) {
			t.Errorf("Pick(%+v) = %v, %v, want %v", tc.ask, planned(got), err, tc.want)
		}
	}
	if _, err := Pick(all, Ask{Only: []string{"nosuch"}}); err == nil || !strings.Contains(err.Error(), "No doctor check matches") ||
		!strings.Contains(err.Error(), "storage") {
		t.Errorf("Pick of an unknown filter = %v, want a refusal that names the areas", err)
	}
	for _, finding := range []string{"nosuch.check/key", "models.dev"} {
		if _, err := Pick(all, Ask{Finding: finding}); err == nil || !strings.Contains(err.Error(), "No doctor check is named") {
			t.Errorf("Pick of finding %q = %v, want it refused", finding, err)
		}
	}
	if got, err := Pick(all, Ask{Client: true, Only: []string{"nosuch"}}); err != nil || len(got) != 0 {
		t.Errorf("Pick of client checks with an unknown filter = %v, %v, want nothing selected and no error", planned(got), err)
	}
}

// TestDismissNeedsACheckAndAFinding verifies that a dismissal names a finding of a check as check/name, that a dismissal stored twice
// is stored once, and that a restore of a finding that is not dismissed is refused.
func TestDismissNeedsACheckAndAFinding(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	d := New(cfg)
	d.Register(Checks{{Name: "sessions.store", Title: "Store", Area: AreaStorage,
		Run: func(context.Context, *config.Config) ([]Finding, error) { return nil, nil }}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]string{
		"sessions.store":     "Name the finding as check/name",
		"sessions.store/":    "Name the finding as check/name",
		"sessions.store/  ":  "Name the finding as check/name",
		"nothing.here/index": "No doctor check is named",
	} {
		if err := d.Dismiss(cfg, ref, false, Ask{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Dismiss(%q) = %v, want a refusal holding %q", ref, err, want)
		}
	}
	for range 2 {
		if err := d.Dismiss(cfg, " sessions.store/index ", false, Ask{}); err != nil {
			t.Fatal(err)
		}
	}
	if got := cfg.GetStringSlice(doctorconfig.Dismissed); !slices.Equal(got, []string{"sessions.store/index"}) {
		t.Fatalf("dismissed = %q, want sessions.store/index once", got)
	}
	if err := d.Dismiss(cfg, "sessions.store/other", true, Ask{}); err == nil || !strings.Contains(err.Error(), "is not dismissed") {
		t.Fatalf("restoring a finding that is not dismissed = %v, want it refused", err)
	}
	if err := d.Dismiss(cfg, "sessions.store/index", true, Ask{}); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetStringSlice(doctorconfig.Dismissed); len(got) != 0 {
		t.Fatalf("dismissed = %q after the restore, want none", got)
	}
}
