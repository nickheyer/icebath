package terminal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	singularityconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/singularity/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
)

// TestTheImageIsToldAsWritten verifies that images returns the expanded reference for runtime use and the unexpanded setting for display.
func TestTheImageIsToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: terminalconfig.Key, Title: "Sandbox"}})
	singularityconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if used, shown := images(cfg); used != "docker://"+sandbox.Image || shown != used {
		t.Fatalf("with no image configured, got used=%s, shown=%s", used, shown)
	}
	t.Setenv("ICEBATH_TEST_IMAGE", "registry.example/never-shown:1")
	t.Setenv("ICEBATH_TEST_SIF", filepath.Join(dir, "never-shown.sif"))
	for written, want := range map[string][2]string{
		"${ICEBATH_TEST_IMAGE}": {"docker://registry.example/never-shown:1", "docker://${ICEBATH_TEST_IMAGE}"},
		"${ICEBATH_TEST_SIF}":   {filepath.Join(dir, "never-shown.sif"), "${ICEBATH_TEST_SIF}"},
	} {
		if err := cfg.Set(singularityconfig.Image, written); err != nil {
			t.Fatal(err)
		}
		if used, shown := images(cfg); used != want[0] || shown != want[1] {
			t.Errorf("images(%q) = (%s, %s), want (%s, %s)", written, used, shown, want[0], want[1])
		}
	}
}
