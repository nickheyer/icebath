package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// Verifies that Told returns the raw written config value for configured programs and the resolved path for auto-detected programs.
func TestTheProgramIsToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_DOCKER_BINARY", "")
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
	program := filepath.Join(dir, "never-shown", "docker")
	if err := os.MkdirAll(filepath.Dir(program), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(program, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_TEST_ENGINE", program)
	if err := cfg.Set(terminalconfig.ContainerProgram, "${ICEBATH_TEST_ENGINE}"); err != nil {
		t.Fatal(err)
	}
	if found := Docker(cfg, nil); found != program {
		t.Fatalf("Docker() = %q, want %q", found, program)
	}
	if told := Told(cfg, program); told != "${ICEBATH_TEST_ENGINE}" {
		t.Fatalf("Told() = %q, want ${ICEBATH_TEST_ENGINE}", told)
	}
	if told := Told(cfg, "/usr/bin/podman"); told != "/usr/bin/podman" {
		t.Fatalf("Told() = %q, want /usr/bin/podman", told)
	}
}
