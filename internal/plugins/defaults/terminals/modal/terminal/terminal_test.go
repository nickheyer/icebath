package terminal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/modal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
)

// Verify that imageShown preserves unexpanded variable references in the Modal image setting.
func TestTheImageIsToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("TERMINAL_MODAL_IMAGE", "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: terminalconfig.Key, Title: "Sandbox"}})
	modalconfig.Register(cfg)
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
	if image(cfg) != sandbox.Image || imageShown(cfg) != sandbox.Image {
		t.Fatalf("unexpected default image=%s, shown=%s", image(cfg), imageShown(cfg))
	}
	t.Setenv("ICEBATH_TEST_IMAGE", "registry.example/never-shown:1")
	if err := cfg.Set(modalconfig.Image, "${ICEBATH_TEST_IMAGE}"); err != nil {
		t.Fatal(err)
	}
	if image(cfg) != "registry.example/never-shown:1" || imageShown(cfg) != "${ICEBATH_TEST_IMAGE}" {
		t.Fatalf("unexpected image=%s, shown=%s", image(cfg), imageShown(cfg))
	}
}
