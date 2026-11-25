package install

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// What follows the name of a program moved aside, then the time it was moved
const asideMark = ".old-"

// Where a new program waits beside the program until it is put in place: in its folder, so putting it there is one rename
func Staged(program string) string {
	return filepath.Join(filepath.Dir(program), "."+filepath.Base(program)+".new")
}

// Puts the staged program in place of the program, both in one folder: one rename where the system lets a running program be replaced,
// and on Windows, which keeps a running program's file, the program renamed aside first and put back when the staged one can't follow.
// Where the old program went, empty when it went nowhere
func Replace(staged, program string) (string, error) {
	return replace(staged, program)
}

// Programs an update moved aside beside the program, oldest first, which processes started before it may still run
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

// Removes the programs moved aside beside the program that no process runs any more, which the system then lets go; those removed
func Sweep(program string) []string {
	var removed []string
	for _, path := range Aside(program) {
		if os.Remove(path) == nil {
			removed = append(removed, path)
		}
	}
	return removed
}
