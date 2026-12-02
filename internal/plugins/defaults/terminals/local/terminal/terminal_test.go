package terminal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// The folder commands start in is the one its variable names, and a log of it says it as the setting writes it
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
		t.Fatalf("the folder is told as %q", told)
	}
	if told := r.told("/elsewhere"); told != "/elsewhere" {
		t.Fatalf("a folder of no setting is told as %q", told)
	}
	if safe := safeCwd(folder, r.told(folder)); safe == "" {
		t.Fatal("no folder is safe")
	}
}
