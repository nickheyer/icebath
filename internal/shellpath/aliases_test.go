package shellpath

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// TestReportListsAllProfileAliasesAndSetupRemovesOnlyOwnOrphans verifies that the report lists every launcher for every profile in
// the settings folder, a deleted profile's launchers as repairable warnings, and no launcher from another settings folder, and that
// SetUp removes the deleted profile's launchers but keeps another settings folder's launcher, even when the request lists its path.
func TestReportListsAllProfileAliasesAndSetupRemovesOnlyOwnOrphans(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "local"))
	t.Setenv(packages.RuntimeDirEnv, filepath.Join(t.TempDir(), "runtime"))

	makeDataDir := func(name string, profiles ...string) (*config.Config, *packages.Packages, *profile.Profiles) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name)
		t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
		t.Setenv(config.ManagedSystemEnv, "")
		cfg := config.New(dir)
		t.Cleanup(func() { cfg.Close() })
		pk := packages.New(cfg)
		pr := profile.New(cfg)
		if err := cfg.Load(); err != nil {
			t.Fatal(err)
		}
		for _, p := range append([]string{profile.Default}, profiles...) {
			if err := os.MkdirAll(cfg.ProfileDir(p), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return cfg, pk, pr
	}

	cfgA, pkA, prA := makeDataDir("data-a", "work", "gone")
	cfgB, _, prB := makeDataDir("data-b", "gone")

	// A live profile with two launchers.
	if _, err := prA.SetAlias("work", "work"); err != nil {
		t.Fatal(err)
	}
	if _, err := prA.SetAlias("work", "work-alt"); err != nil {
		t.Fatal(err)
	}
	// A profile the test deletes below, which leaves two data-a launchers behind.
	if _, err := prA.SetAlias("gone", "gone-one"); err != nil {
		t.Fatal(err)
	}
	if _, err := prA.SetAlias("gone", "gone-two"); err != nil {
		t.Fatal(err)
	}
	// A launcher left behind in another settings folder, data-b.
	if _, err := prB.SetAlias("gone", "foreign-gone"); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(cfgA.ProfileDir("gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(cfgB.ProfileDir("gone")); err != nil {
		t.Fatal(err)
	}

	sp := New(cfgA, pkA)
	t.Cleanup(func() { _ = sp.Close() })
	report := sp.Report(t.Context())

	byKey := map[string]Item{}
	for _, it := range report.Items {
		if it.Group == GroupLaunchers {
			byKey[it.Key] = it
		}
	}
	for _, want := range []string{"alias:work", "alias:work-alt", "alias:gone-one", "alias:gone-two"} {
		if _, ok := byKey[want]; !ok {
			t.Fatalf("the report has no item %s, only the launcher items %v", want, byKey)
		}
	}
	if _, leaked := byKey["alias:foreign-gone"]; leaked {
		t.Fatal("the report included another settings folder's launcher")
	}
	for key, want := range map[string]string{"alias:work": "work", "alias:work-alt": "work", "alias:gone-one": "gone"} {
		if got := byKey[key].Profile; got != want {
			t.Errorf("%s is about the profile %q, want %q", key, got, want)
		}
	}

	var orphanFiles []string
	for _, key := range []string{"alias:gone-one", "alias:gone-two"} {
		it := byKey[key]
		if it.State != Warn || !it.Repairs || len(it.Files) != 1 {
			t.Fatalf("%s = %+v, want repairable Warn with 1 file", key, it)
		}
		orphanFiles = append(orphanFiles, it.Files...)
	}

	// The request lists foreign-gone's path too, so the test sees that SetUp removes only the launchers in cfgA's settings folder.
	foreignPath, err := profile.AliasPath("foreign-gone")
	if err != nil {
		t.Fatal(err)
	}
	files := append(orphanFiles, foreignPath)
	if _, _, err := sp.SetUp(t.Context(), files); err != nil {
		t.Fatalf("SetUp: %v", err)
	}

	for _, gone := range []string{"gone-one", "gone-two"} {
		p, err := profile.AliasPath(gone)
		if err != nil {
			t.Fatal(err)
		}
		if fsx.Lexists(p) {
			t.Fatalf("the deleted profile's launcher %s still exists after SetUp", p)
		}
	}
	for _, kept := range []string{"work", "work-alt", "foreign-gone"} {
		p, err := profile.AliasPath(kept)
		if err != nil {
			t.Fatal(err)
		}
		if !fsx.Lexists(p) {
			t.Fatalf("launcher %s was removed by SetUp", p)
		}
	}
}
