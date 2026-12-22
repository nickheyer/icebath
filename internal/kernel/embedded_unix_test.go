//go:build unix

package kernel

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

// systemKept reads what a server could change of this process on a Unix system: the limit on open files and, where the system shows
// it to the process, its title.
func systemKept(t *testing.T) string {
	t.Helper()
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	said := fmt.Sprintf("open files %d of %d", limit.Cur, limit.Max)
	// Linux shows the title in the process's comm file, which other systems do not have.
	if title, err := os.ReadFile("/proc/self/comm"); err == nil {
		said += ", title " + strings.TrimSpace(string(title))
	}
	return said
}
