package projects

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	projectsconfig "github.com/lotekrelay/icebath/v2/internal/projects/config"
)

// Verify an active project variable reference is validated by its expanded value, while errors cite the raw reference.
func TestTheActiveProjectIsJudgedAsRead(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := New(cfg, nil, nil)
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
	t.Setenv("ICEBATH_TEST_PROJECT", "never-said")
	err := p.checkActive(cfg, projectsconfig.Active, "${ICEBATH_TEST_PROJECT}")
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_PROJECT}") || strings.Contains(err.Error(), "never-said") {
		t.Fatalf("expected error citing ${ICEBATH_TEST_PROJECT}, got %v", err)
	}
	if done, err := p.writeActive(cfg, projectsconfig.Active, "${ICEBATH_TEST_PROJECT}"); done || err == nil {
		t.Fatalf("writeActive unexpectedly succeeded for unknown project: %v, %v", done, err)
	}
}
