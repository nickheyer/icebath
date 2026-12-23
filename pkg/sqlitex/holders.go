package sqlitex

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// foreignBudget limits how long a scan for external open-file holders waits before timing out fail-closed.
const foreignBudget = 30 * time.Second

// foreignDeleted is the suffix Linux appends to /proc/fd link targets for unlinked files.
const foreignDeleted = " (deleted)"

// Holder represents another process holding a database or sidecar open, or an inconclusive scan entry when Unsure is true.
type Holder struct {
	// PID is the holder process ID, or 0 for global scan failures.
	PID int
	// Target is the open file path or the failure reason when Unsure is true.
	Target string
	// Unsure indicates the scan could not inspect a process, file, or system table.
	Unsure bool
}

// Foreign returns other processes holding path or its SQLite sidecars open (resolved past symlinks), failing closed with Unsure entries on unreadable targets or timeouts.
// suspect filters processes with uninspectable descriptor tables (such as those owned by other users), and a nil suspect skips them.
func Foreign(path string, suspect func(pid int) bool) []Holder {
	if suspect == nil {
		suspect = func(int) bool { return false }
	}
	var stop atomic.Bool
	done := make(chan []Holder, 1)
	go func() { done <- foreignScan(path, suspect, &stop) }()
	timer := time.NewTimer(foreignBudget)
	defer timer.Stop()
	select {
	case found := <-done:
		return found
	case <-timer.C:
		// Signal the scanner to exit after the current kernel call returns.
		stop.Store(true)
		return []Holder{{Unsure: true, Target: fmt.Sprintf("open-file scan exceeded %s and was stopped", foreignBudget)}}
	}
}

// foreignFamily returns the symlink-resolved database path followed by its sidecar paths.
func foreignFamily(path string) []string {
	resolved := fsx.Resolved(path)
	family := []string{resolved}
	for _, sidecar := range sidecars {
		family = append(family, resolved+sidecar)
	}
	return family
}

// foreignKnown reports whether dev and ino are both non-zero, rejecting synthetic zero identities from some network filesystems.
func foreignKnown(dev, ino uint64) bool {
	return dev != 0 && ino != 0
}

// foreignGone reports whether err indicates a process exited or closed a descriptor during inspection.
func foreignGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EBADF)
}

// Describe formats a process ID and its command line for diagnostics, or "PID <n> (command line unavailable)".
func Describe(pid int) string {
	argv := Argv(pid)
	if len(argv) == 0 {
		return fmt.Sprintf("PID %d (command line unavailable)", pid)
	}
	words := append([]string{foreignBase(argv[0])}, argv[1:]...)
	return fmt.Sprintf("PID %d (%s)", pid, strings.Join(strings.Fields(strings.Join(words, " ")), " "))
}

// foreignBase returns the base filename of program, or empty if program is empty.
func foreignBase(program string) string {
	if program == "" {
		return ""
	}
	return filepath.Base(program)
}

// SameProgram reports whether argv[0] matches the current executable's base name (case-insensitive, ignoring .exe).
func SameProgram(argv []string) bool {
	if len(argv) == 0 || argv[0] == "" {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	return foreignProgram(argv[0]) == foreignProgram(exe)
}

// foreignProgram returns the lowercased base name of path without a .exe suffix.
func foreignProgram(path string) string {
	return strings.TrimSuffix(strings.ToLower(foreignBase(path)), ".exe")
}

// LiveWriter reports whether any process (including this one) may be writing or holding path.
// It checks Foreign first and then probes with PRAGMA locking_mode=EXCLUSIVE and BEGIN IMMEDIATE without waiting. Context cancellation counts as busy.
func LiveWriter(ctx context.Context, path string, suspect func(pid int) bool) bool {
	if len(Foreign(path, suspect)) > 0 {
		return true
	}
	addr, err := URI(path, "mode=rw&_pragma=busy_timeout(0)")
	if err != nil {
		return false
	}
	conn, release, err := open(ctx, addr)
	if err != nil {
		return busy(err) || ctx.Err() != nil
	}
	defer release()
	// Reset locking_mode to NORMAL before closing so the database is not left exclusively locked.
	defer conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA locking_mode=NORMAL")
	for _, statement := range []string{"PRAGMA locking_mode=EXCLUSIVE", "BEGIN IMMEDIATE", "ROLLBACK"} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return busy(err) || ctx.Err() != nil
		}
	}
	return false
}
