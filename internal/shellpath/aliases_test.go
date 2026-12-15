package shellpath

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

func TestReportListsAllProfileAliasesAndSetupRemovesOnlyOwnOrphans(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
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

	// Live profile with two aliases.
	if _, err := prA.SetAlias("work", "work"); err != nil {
		t.Fatal(err)
	}
	if _, err := prA.SetAlias("work", "work-alt"); err != nil {
		t.Fatal(err)
	}
	// Profile that will be deleted, leaving two orphaned aliases in data-a.
	if _, err := prA.SetAlias("gone", "gone-one"); err != nil {
		t.Fatal(err)
	}
	if _, err := prA.SetAlias("gone", "gone-two"); err != nil {
		t.Fatal(err)
	}
	// Orphaned alias belonging to another data folder (data-b).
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
		if it.Group == GroupProfiles {
			byKey[it.Key] = it
		}
	}
	for _, want := range []string{"alias:work", "alias:work-alt", "alias:gone-one", "alias:gone-two"} {
		if _, ok := byKey[want]; !ok {
			t.Fatalf("Report missing %s; got profile items %v", want, byKey)
		}
	}
	if _, leaked := byKey["alias:foreign-gone"]; leaked {
		t.Fatal("Report included alias belonging to another data folder")
	}

	var orphanFiles []string
	for _, key := range []string{"alias:gone-one", "alias:gone-two"} {
		it := byKey[key]
		if it.State != Warn || !it.Repairs || len(it.Files) != 1 {
			t.Fatalf("%s = %+v, want repairable Warn with 1 file", key, it)
		}
		orphanFiles = append(orphanFiles, it.Files...)
	}

	// Pass foreign-gone's path too to verify SetUp only removes aliases belonging to cfgA's data folder.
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
			t.Fatalf("orphaned alias %s still exists after SetUp", p)
		}
	}
	for _, kept := range []string{"work", "work-alt", "foreign-gone"} {
		p, err := profile.AliasPath(kept)
		if err != nil {
			t.Fatal(err)
		}
		if !fsx.Lexists(p) {
			t.Fatalf("alias %s was unexpectedly removed by SetUp", p)
		}
	}
}
