//go:build unix

package icebath

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

// systemKept reads what a server could change in this process on a Unix system: the limit on open files, the file mode mask and, where
// the system shows it to the process, its title.
func systemKept(t *testing.T) string {
	t.Helper()
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	// The mask is read by setting it, so it is set back at once.
	mask := syscall.Umask(0o077)
	syscall.Umask(mask)
	said := fmt.Sprintf("open files %d of %d, file mode mask %o", limit.Cur, limit.Max, mask)
	// Linux shows the title in the process's comm file, which other systems do not have.
	if title, err := os.ReadFile("/proc/self/comm"); err == nil {
		said += ", title " + strings.TrimSpace(string(title))
	}
	return said
}
