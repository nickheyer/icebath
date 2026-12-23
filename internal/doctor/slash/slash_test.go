package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorserver "github.com/lotekrelay/icebath/v2/internal/doctor/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// TestDoctorRunsForTheProfileAnAtPrefixNames verifies that /doctor @work reports on the profile work, with the check run against that
// profile's settings, that /doctor alone reports on the session's profile, and that a profile that does not exist is refused.
func TestDoctorRunsForTheProfileAnAtPrefixNames(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	dr := doctor.New(cfg)
	var seen []string
	dr.Register(doctor.Checks{{Name: "sys.profile", Title: "Profile", Area: doctor.AreaSystem,
		Run: func(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
			seen = append(seen, cfg.Profile())
			return []doctor.Finding{{Status: doctor.Warn, Text: "Checked " + cfg.Profile(), Key: "seen"}}, nil
		}}})
	srv := server.New(cfg)
	c := commands{verbs: doctorserver.Register(srv, cfg, dr)}
	t.Cleanup(func() {
		srv.Close()
		cfg.Close()
	})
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
	said, err := c.doctor(t.Context(), &slash.Call{Config: cfg, Argument: "@work sys.profile"})
	if err != nil || !strings.HasPrefix(said, "**Doctor (work)**") || !strings.Contains(said, "Checked work") {
		t.Fatalf("/doctor @work sys.profile = %q, %v, want the report on work", said, err)
	}
	said, err = c.doctor(t.Context(), &slash.Call{Config: cfg, Argument: "sys.profile"})
	if err != nil || !strings.HasPrefix(said, "**Doctor**") || !strings.Contains(said, "Checked default") {
		t.Fatalf("/doctor sys.profile = %q, %v, want the report on the session's profile", said, err)
	}
	if said, err := c.doctor(t.Context(), &slash.Call{Config: cfg, Argument: "@missing"}); err == nil {
		t.Fatalf("/doctor @missing = %q, want the profile refused", said)
	}
	if len(seen) != 2 || seen[0] != "work" || seen[1] != "default" {
		t.Fatalf("the check ran for %v, want work then default", seen)
	}
}
