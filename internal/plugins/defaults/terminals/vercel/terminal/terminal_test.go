package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	vercelconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/vercel/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// TestRefusalsAreToldAsWritten verifies that invalid runtime errors report unexpanded setting values and that Disk settings are ignored.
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
		t.Fatalf("runtime = %q, want never-shown-runtime", runtime)
	}
	resources, err := terminal.SandboxResources(cfg)
	if err != nil || resources.Disk != 20480 {
		t.Fatalf("resources = %+v, err = %v", resources, err)
	}
	err = unready(cfg, runtime, resources, nil)
	if err == nil || !strings.Contains(err.Error(), `"${ICEBATH_TEST_RUNTIME}"`) || strings.Contains(err.Error(), "never-shown") {
		t.Fatalf("expected error referencing unexpanded runtime %q, got %v", "${ICEBATH_TEST_RUNTIME}", err)
	}
	checks, _ := doctor(cfg, "", false)
	if len(checks) == 0 || checks[0].Label != "Runtime" || !strings.Contains(checks[0].Detail, `"${ICEBATH_TEST_RUNTIME}"`) {
		t.Fatalf("expected Runtime doctor check with %q, got %+v", "${ICEBATH_TEST_RUNTIME}", checks)
	}
	// Vercel manages disk sizing automatically, so Disk never causes an error.
	if err = unready(cfg, "", resources, nil); err != nil && strings.Contains(err.Error(), "Disk") {
		t.Fatalf("unexpected Disk error: %v", err)
	}
}
