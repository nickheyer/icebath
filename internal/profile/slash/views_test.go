package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// quiet is a status registrant that reports nothing.
type quiet struct{}

func (quiet) Sections(context.Context, status.Ask) []status.Section { return nil }

func testProfiles(t *testing.T) (*config.Config, *profile.Profiles) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	pr := profile.New(cfg)
	t.Cleanup(func() { _ = pr.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	return cfg, pr
}

// TestExportDescribesWithoutBuilding verifies that /export answers for an existing profile without building its archive, which reads
// every file of the profile folder, and refuses a profile that does not exist or a name that is no profile name.
func TestExportDescribesWithoutBuilding(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	cfg, pr := testProfiles(t)
	// A file nobody may read makes building the archive fail, so an answer proves the archive was not built.
	unreadable := filepath.Join(cfg.ProfileDir("work"), "notes.txt")
	if err := os.WriteFile(unreadable, []byte("kept"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pr.Export("work"); err == nil {
		t.Fatal("Export(work) built an archive of a folder with an unreadable file, so the test proves nothing")
	}
	c := commands{profiles: pr, told: quiet{}}
	export := func(argument string) (string, error) {
		call := &slash.Call{Argument: argument, Config: cfg}
		return c.export(t.Context(), call)
	}
	said, err := export("@work")
	if err != nil {
		t.Fatalf("/export @work = %v, want an answer that does not build the archive", err)
	}
	if !strings.Contains(said, "Profile work ") {
		t.Errorf("/export @work = %q, want it to name the profile", said)
	}
	if said, err := export("WORK"); err != nil || !strings.Contains(said, "Profile work ") {
		t.Errorf("/export WORK = (%q, %v), want the canonical profile work", said, err)
	}
	if said, err := export(""); err != nil || !strings.Contains(said, "Profile "+profile.Default+" ") {
		t.Errorf("/export = (%q, %v), want the caller's own profile", said, err)
	}
	for _, argument := range []string{"@nosuch", "../work", "@a/b"} {
		if said, err := export(argument); err == nil {
			t.Errorf("/export %s = %q, want a refusal", argument, said)
		}
	}
}

// TestProfilesListsEveryProfileTheConnectionReaches verifies the text answer of /profiles.
func TestProfilesListsEveryProfileTheConnectionReaches(t *testing.T) {
	cfg, pr := testProfiles(t)
	c := commands{profiles: pr, told: quiet{}}
	said, err := c.listed(t.Context(), &slash.Call{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if want := "Profiles: " + profile.Default + " [active], work."; said != want {
		t.Errorf("/profiles = %q, want %q", said, want)
	}
}
