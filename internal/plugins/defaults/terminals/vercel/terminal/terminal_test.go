package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	vercelconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/vercel/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// A runtime Vercel lacks and a disk it does not give are read from their variables, and refused as the settings write them
func TestRefusalsAreToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, variable := range []string{"TERMINAL_CONTAINER_CPU", "TERMINAL_CONTAINER_MEMORY", "TERMINAL_CONTAINER_DISK",
		"TERMINAL_VERCEL_RUNTIME", "VERCEL_OIDC_TOKEN"} {
		t.Setenv(variable, "")
	}
	cfg := config.New(dir)
	terminalconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	vercelconfig.Register(cfg)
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
	t.Setenv("ICEBATH_TEST_RUNTIME", "never-shown-runtime")
	t.Setenv("ICEBATH_TEST_DISK", "20480")
	if err := cfg.Set(vercelconfig.Runtime, "${ICEBATH_TEST_RUNTIME}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(terminalconfig.ContainerDisk, "${ICEBATH_TEST_DISK}"); err != nil {
		t.Fatal(err)
	}
	runtime := setting(cfg, vercelconfig.Runtime)
	if runtime != "never-shown-runtime" {
		t.Fatalf("the runtime reads %q", runtime)
	}
	resources, err := terminal.SandboxResources(cfg)
	if err != nil || resources.Disk != 20480 {
		t.Fatalf("the sandbox is given %+v: %v", resources, err)
	}
	err = unready(cfg, runtime, resources, nil)
	if err == nil || !strings.Contains(err.Error(), `"${ICEBATH_TEST_RUNTIME}"`) || strings.Contains(err.Error(), "never-shown") {
		t.Fatalf("a runtime Vercel lacks is refused as %v", err)
	}
	checks, _ := doctor(cfg, "", false)
	if len(checks) == 0 || checks[0].Label != "Runtime" || !strings.Contains(checks[0].Detail, `"${ICEBATH_TEST_RUNTIME}"`) {
		t.Fatalf("the page of the place says %+v", checks)
	}
	err = unready(cfg, "", resources, nil)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_DISK} MB") || strings.Contains(err.Error(), "20,480") {
		t.Fatalf("a disk Vercel does not give is refused as %v", err)
	}
}
