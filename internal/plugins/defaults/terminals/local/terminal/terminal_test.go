package terminal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// Verify that told preserves unexpanded Cwd variable references and safeCwd handles them.
func TestTheFolderIsToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("TERMINAL_CWD", "")
	cfg := config.New(dir)
	terminalconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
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
	folder := filepath.Join(dir, "never-shown")
	t.Setenv("ICEBATH_TEST_DIR", folder)
	if err := cfg.Set(terminalconfig.Cwd, "${ICEBATH_TEST_DIR}"); err != nil {
		t.Fatal(err)
	}
	r := &runner{spec: &terminal.Spec{Config: cfg}}
	if told := r.told(folder); told != "${ICEBATH_TEST_DIR}" {
		t.Fatalf("unexpected told folder: %q", told)
	}
	if told := r.told("/elsewhere"); told != "/elsewhere" {
		t.Fatalf("unexpected unconfigured folder: %q", told)
	}
	if safe := safeCwd(folder, r.told(folder)); safe == "" {
		t.Fatal("safeCwd returned empty path")
	}
}
