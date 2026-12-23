package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// Verify that overLimit logs the raw disk setting expression without expanding variables.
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
		t.Fatalf("unexpected sandbox resources %+v: %v", resources, err)
	}
	if said := overLimit(cfg); !strings.Contains(said, "${ICEBATH_TEST_DISK} MB") || strings.Contains(said, "98765") {
		t.Fatalf("unexpected overLimit message %q", said)
	}
}

// Verify two profiles of this computer, and the same profile of another icebath, run one task in sandboxes of different names on an
// account they share, so none resumes, shares or deletes another's, and each sandbox carries its task, its profile and its computer.
func TestEachProfileRunsATaskInASandboxOfItsOwn(t *testing.T) {
	here, there := config.New(filepath.Join(t.TempDir(), "here")), config.New(filepath.Join(t.TempDir(), "there"))
	t.Cleanup(func() {
		here.Close()
		there.Close()
	})
	names := map[string]string{}
	for who, cfg := range map[string]*config.Config{"default": here.In("default"), "work": here.In("work"),
		"default elsewhere": there.In("default")} {
		name := sandboxName(cfg, "session_default")
		if !strings.HasPrefix(name, "icebath-") || name != sandboxName(cfg, "session_default") {
			t.Errorf("%s: the sandbox name %q is not an icebath name that stays the same", who, name)
		}
		marks := labels(cfg, "session_default")
		if marks[taskLabel] != "session_default" || marks[profileLabel] != terminal.ProfileTag(cfg) || marks[computerLabel] != computer(cfg) {
			t.Errorf("%s: the sandbox is labeled %v", who, marks)
		}
		names[who] = name
	}
	for a, first := range names {
		for b, second := range names {
			if a != b && first == second {
				t.Errorf("%s and %s both run the task in %q", a, b, first)
			}
		}
	}
	if computer(here.In("default")) != computer(here.In("work")) || computer(here.In("default")) == computer(there.In("default")) {
		t.Error("the computer label does not name one icebath for all of its profiles and another icebath apart")
	}
}
