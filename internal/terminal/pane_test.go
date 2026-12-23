package terminal

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Verify the pane credential leaves this process's environment with DropPaneToken, and that neither the environment of an agent's
// command nor that of a program the server runs for itself carries it or the service manager's variables.
func TestThePaneTokenReachesNoChild(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(PaneToken, "0123456789abcdef012345")
	t.Setenv("NOTIFY_SOCKET", "/run/systemd/notify")
	cfg := config.New(dir)
	host := New(cfg, nil)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for _, entry := range ownEnviron() {
		if name, _, _ := strings.Cut(entry, "="); strings.EqualFold(name, PaneToken) || name == "NOTIFY_SOCKET" {
			t.Errorf("ownEnviron carries %s", entry)
		}
	}
	env := host.ChildEnv(cfg, map[string]string{PaneToken: "0123456789abcdef012345"})
	if _, present := env[PaneToken]; present {
		t.Errorf("ChildEnv carries %s", PaneToken)
	}
	DropPaneToken()
	if _, present := os.LookupEnv(PaneToken); present {
		t.Fatalf("%s is still set after DropPaneToken, so a child process would inherit it", PaneToken)
	}
}

// Verify a child's PATH never gains the folder of an icebath program, while it still gains the standard folders it lacks.
func TestAChildsPathLeavesTheIcebathProgramOut(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "icebath"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	got := completePath(cfg, "/opt/tools")
	entries := filepath.SplitList(got)
	if slices.Contains(entries, bin) {
		t.Errorf("completePath = %q, want the folder of the icebath program left out", got)
	}
	if len(entries) == 0 || entries[0] != "/opt/tools" {
		t.Errorf("completePath = %q, want the child's own PATH first", got)
	}
}
