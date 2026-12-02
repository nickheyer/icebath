package projects

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	projectsconfig "github.com/nickheyer/icebath/v2/internal/projects/config"
)

// Where new sessions start written as a reference to a variable is judged by the project the variable names, refused naming the reference
// rather than the variable's value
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
		t.Fatalf("a project there is none of is refused as %v", err)
	}
	if done, err := p.writeActive(cfg, projectsconfig.Active, "${ICEBATH_TEST_PROJECT}"); done || err == nil {
		t.Fatalf("a project there is none of was kept: %v, %v", done, err)
	}
}
