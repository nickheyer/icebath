package sqlitex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Damage classification constants for invalid or corrupt database files.
const (
	NotADatabase = "notadb"
	Zeroed       = "zeroed"
	OtherVersion = "other-version"
)

// sidecars lists the journal suffixes SQLite creates beside a database file.
var sidecars = []string{"-wal", "-shm", "-journal"}

// Damaged classifies a database file as Zeroed (all-zero or empty with non-empty sidecars) or NotADatabase (non-SQLite header).
// Returns an empty string for a missing file, an empty file without journals, or a file starting with the SQLite header, along with its size.
func Damaged(path string) (string, int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	header := make([]byte, 16)
	n, _ := io.ReadFull(f, header)
	switch {
	case n == 16 && string(header) == "SQLite format 3\x00":
		return "", info.Size(), nil
	case info.Size() == 0 && !journaled(path):
		return "", 0, nil
	case strings.Trim(string(header[:n]), "\x00") == "" && zeros(f):
		return Zeroed, info.Size(), nil
	}
	return NotADatabase, info.Size(), nil
}

// zeros reports whether r yields only zero bytes until EOF.
func zeros(r io.Reader) bool {
	buf := make([]byte, 64<<10)
	for {
		n, err := r.Read(buf)
		for _, b := range buf[:n] {
			if b != 0 {
				return false
			}
		}
		if err != nil {
			return err == io.EOF
		}
	}
}

// journaled reports whether a non-empty WAL or rollback journal exists beside path.
func journaled(path string) bool {
	for _, sidecar := range []string{"-wal", "-journal"} {
		if info, err := os.Stat(path + sidecar); err == nil && info.Size() > 0 {
			return true
		}
	}
	return false
}

// Aside renames path and its existing sidecars to <path>.<kind>-YYYYMMDD-HHMMSS-<pid>.bak (with a numeric suffix on collision).
// It rolls back any partial renames on error and returns the new path.
func Aside(path, kind string) (string, error) {
	base := fmt.Sprintf("%s.%s-%s-%d", path, kind, time.Now().Format("20060102-150405"), os.Getpid())
	backup := base + ".bak"
	for i := 1; fsx.Lexists(backup); i++ {
		backup = fmt.Sprintf("%s-%d.bak", base, i)
	}
	if err := os.Rename(path, backup); err != nil {
		return "", err
	}
	moved := []string{""}
	for _, sidecar := range sidecars {
		err := os.Rename(path+sidecar, backup+sidecar)
		if err == nil {
			moved = append(moved, sidecar)
			continue
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		// Roll back all renames if a sidecar fails so journals do not remain beside a new database.
		for _, back := range moved {
			os.Rename(backup+back, path+back)
		}
		return "", err
	}
	return backup, nil
}

// Locked runs fn while holding lock up to timeout, passing whether the lock was acquired.
func Locked(lock string, timeout time.Duration, fn func(locked bool) error) error {
	release, err := fsx.Lock(context.Background(), lock, timeout)
	if err != nil {
		return fn(false)
	}
	defer release()
	return fn(true)
}

// FirstOpen runs fn while holding <path>.quarantine.lock to serialize quarantine or migration operations on first open.
func FirstOpen(path string, timeout time.Duration, fn func(locked bool) error) error {
	return Locked(path+".quarantine.lock", timeout, fn)
}
