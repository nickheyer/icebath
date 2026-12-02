package terminal

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// What a sandbox is given reads the variables its settings name, and a value that comes to no number is refused as it is written
func TestSandboxResourcesAreRefusedAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, variable := range []string{"TERMINAL_CONTAINER_CPU", "TERMINAL_CONTAINER_MEMORY", "TERMINAL_CONTAINER_DISK"} {
		t.Setenv(variable, "")
	}
	base := config.New(dir)
	tm := New(base, hooks.New(base))
	if err := base.Load(); err != nil {
		t.Fatal(err)
	}
	if err := base.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		base.Close()
	})
	t.Setenv("ICEBATH_TEST_CPUS", "2.5")
	t.Setenv("ICEBATH_TEST_MEMORY", "4096")
	t.Setenv("ICEBATH_TEST_DISK", "a-disk-never-shown")
	for key, value := range map[string]string{terminalconfig.ContainerCPU: "${ICEBATH_TEST_CPUS}",
		terminalconfig.ContainerMemory: "${ICEBATH_TEST_MEMORY}", terminalconfig.ContainerDisk: "${ICEBATH_TEST_DISK}"} {
		if err := base.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	_, err := SandboxResources(base)
	if err == nil || !strings.Contains(err.Error(), `"${ICEBATH_TEST_DISK}"`) || strings.Contains(err.Error(), "never-shown") {
		t.Fatalf("a disk that is no number says %v", err)
	}
	if err := base.Set(terminalconfig.ContainerDisk, "${ICEBATH_TEST_UNSET_DISK}"); err != nil {
		t.Fatal(err)
	}
	if _, err := SandboxResources(base); err == nil || !strings.Contains(err.Error(), "ICEBATH_TEST_UNSET_DISK is not set") {
		t.Fatalf("a disk whose variable is not set says %v", err)
	}
	if err := base.Set(terminalconfig.ContainerDisk, 20480); err != nil {
		t.Fatal(err)
	}
	resources, err := SandboxResources(base)
	if err != nil || resources.CPU != 2.5 || resources.Memory != 4096 || resources.Disk != 20480 {
		t.Fatalf("a sandbox is given %+v: %v", resources, err)
	}
}
