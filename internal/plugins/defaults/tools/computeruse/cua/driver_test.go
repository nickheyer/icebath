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

// A driver the settings name by a reference runs from the program the variable names, and is said as the settings write it
func TestTheDriverIsSaidAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(cuconfig.DriverCommandEnv, "")
	base := config.New(dir)
	host := terminal.New(base, hooks.New(base))
	base.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	cuconfig.Register(base)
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
		t.Fatalf("the driver runs from %q: %v", binary, err)
	}
	if shown := d.Shown(base, binary); shown != "${ICEBATH_TEST_DRIVER}" {
		t.Fatalf("the driver is said as %q", shown)
	}
	if shown := d.Shown(base, "/elsewhere/cua-driver"); shown != "/elsewhere/cua-driver" {
		t.Fatalf("another driver is said as %q", shown)
	}
}
