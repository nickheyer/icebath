package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	profileconfig "github.com/lotekrelay/icebath/v2/internal/profile/config"
)

// Verify checkOpening expands environment variable references when validating the startup profile
// and quotes the raw reference (rather than the expanded value) in error messages.
func TestTheOpeningProfileIsJudgedAsRead(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := New(cfg)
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
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_START", "work")
	if err := p.checkOpening(cfg, profileconfig.Start, "${ICEBATH_TEST_START}"); err != nil {
		t.Fatalf("valid env-referenced opening profile rejected: %v", err)
	}
	t.Setenv("ICEBATH_TEST_START", "never-said")
	err := p.checkOpening(cfg, profileconfig.Start, "${ICEBATH_TEST_START}")
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_START}") || strings.Contains(err.Error(), "never-said") {
		t.Fatalf("missing env-referenced opening profile error = %v; want reference without expanded value", err)
	}
	if !strings.Contains(err.Error(), "/profiles create <name>") {
		t.Fatalf("missing env-referenced opening profile error = %v; want the command that creates the profile", err)
	}
	t.Setenv("ICEBATH_TEST_START", "Not a profile, s3cret")
	err = p.checkOpening(cfg, profileconfig.Start, "${ICEBATH_TEST_START}")
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_START}") || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("invalid env-referenced opening profile error = %v; want reference without expanded value", err)
	}
}
