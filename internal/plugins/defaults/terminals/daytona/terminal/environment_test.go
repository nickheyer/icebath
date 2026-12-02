package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// A disk asked for beyond what Daytona gives is read from its variable, and the log says it as the setting writes it
func TestTheDiskIsToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, variable := range []string{"TERMINAL_CONTAINER_CPU", "TERMINAL_CONTAINER_MEMORY", "TERMINAL_CONTAINER_DISK"} {
		t.Setenv(variable, "")
	}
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
	t.Setenv("ICEBATH_TEST_DISK", "98765")
	if err := cfg.Set(terminalconfig.ContainerDisk, "${ICEBATH_TEST_DISK}"); err != nil {
		t.Fatal(err)
	}
	if resources, err := terminal.SandboxResources(cfg); err != nil || resources.Disk != 98765 {
		t.Fatalf("the sandbox is given %+v: %v", resources, err)
	}
	if said := overLimit(cfg); !strings.Contains(said, "${ICEBATH_TEST_DISK} MB") || strings.Contains(said, "98765") {
		t.Fatalf("the log says %q", said)
	}
}
