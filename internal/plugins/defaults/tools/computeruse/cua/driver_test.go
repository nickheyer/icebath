package cua

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// TestTheDriverIsSaidAsWritten verifies that env var references in driver_command resolve for execution while staying unexpanded in display output.
func TestTheDriverIsSaidAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(cuconfig.DriverCommandEnv, "")
	base := config.New(dir)
	host := terminal.New(base, hooks.New(base))
	base.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	cuconfig.Register(base, nil)
	if err := base.Load(); err != nil {
		t.Fatal(err)
	}
	if err := base.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		base.Close()
	})
	program := filepath.Join(dir, "never-shown", "cua-driver")
	if err := os.MkdirAll(filepath.Dir(program), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(program, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_TEST_DRIVER", program)
	if err := base.Set(cuconfig.DriverCommand, "${ICEBATH_TEST_DRIVER}"); err != nil {
		t.Fatal(err)
	}
	d := New(host, nil, nil)
	binary, err := d.Command(base, "")
	if err != nil || binary != program {
		t.Fatalf("Command() = %q, err = %v; want %q", binary, err, program)
	}
	if shown := d.Shown(base, binary); shown != "${ICEBATH_TEST_DRIVER}" {
		t.Fatalf("Shown() = %q, want %q", shown, "${ICEBATH_TEST_DRIVER}")
	}
	if shown := d.Shown(base, "/elsewhere/cua-driver"); shown != "/elsewhere/cua-driver" {
		t.Fatalf("Shown() = %q, want %q", shown, "/elsewhere/cua-driver")
	}
}
