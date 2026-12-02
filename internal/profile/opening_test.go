package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
)

// The profile icebath opens with written as a reference to a variable is judged by the profile the variable names, and refused naming the
// reference rather than the variable's value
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
		t.Fatalf("a profile the variable names is refused: %v", err)
	}
	t.Setenv("ICEBATH_TEST_START", "never-said")
	err := p.checkOpening(cfg, profileconfig.Start, "${ICEBATH_TEST_START}")
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_START}") || strings.Contains(err.Error(), "never-said") {
		t.Fatalf("a profile there is none of is refused as %v", err)
	}
}
