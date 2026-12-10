package install

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Filename suffix prefix used when backing up a locked Windows executable during replacement.
const asideMark = ".old-"

// Staged returns the staging path in the same directory as program for atomic replacement.
func Staged(program string) string {
	return filepath.Join(filepath.Dir(program), "."+filepath.Base(program)+".new")
}

// Replace atomically replaces program with staged, returning the backup path if the old binary was backed up on Windows.
func Replace(staged, program string) (string, error) {
	return replace(staged, program)
}

// Aside returns old binary backups left beside program, sorted oldest first.
func Aside(program string) []string {
	entries, err := os.ReadDir(filepath.Dir(program))
	if err != nil {
		return nil
	}
	prefix := filepath.Base(program) + asideMark
	var found []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) && entry.Type().IsRegular() {
			found = append(found, filepath.Join(filepath.Dir(program), entry.Name()))
		}
	}
	slices.Sort(found)
	return found
}

// Sweep deletes unlocked backup binaries left beside program and returns the removed paths.
func Sweep(program string) []string {
	var removed []string
	for _, path := range Aside(program) {
		if os.Remove(path) == nil {
			removed = append(removed, path)
		}
	}
	return removed
}
