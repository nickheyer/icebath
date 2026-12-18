package install

import (
	"context"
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

// Replace atomically replaces program with staged, returning the backup path if the old binary was backed up on Windows. It holds the
// backups lock (keepBackups) while it moves the binaries.
func Replace(staged, program string) (string, error) {
	release, err := keepBackups(context.Background(), program)
	if err != nil {
		return "", err
	}
	defer release()
	return replace(staged, program)
}

// Restore puts the newest backup binary left beside program back in place of program, for an update that moved the binary aside and
// stopped before the new one was in place. It reports false when no backup is there, and holds the backups lock (keepBackups) while it
// looks and moves.
func Restore(program string) (bool, error) {
	release, err := keepBackups(context.Background(), program)
	if err != nil {
		return false, err
	}
	defer release()
	aside := Aside(program)
	if len(aside) == 0 {
		return false, nil
	}
	return true, os.Rename(aside[len(aside)-1], program)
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

// Sweepable reports whether Sweep would remove a backup binary left beside program now. It removes nothing to find out, and it looks
// while it holds the backups lock (keepBackups), so no other look, sweep, swap, restore or discard runs at the same time. It answers
// false when that lock cannot be held, since Sweep then removes nothing either.
func Sweepable(ctx context.Context, program string) bool {
	if len(Aside(program)) == 0 {
		return false
	}
	release, err := keepBackups(ctx, program)
	if err != nil {
		return false
	}
	defer release()
	return slices.ContainsFunc(Aside(program), removable)
}

// Sweep deletes unlocked backup binaries left beside program and returns the removed paths. It holds the backups lock (keepBackups)
// while it deletes, and removes nothing when that lock cannot be held.
func Sweep(program string) []string {
	release, err := keepBackups(context.Background(), program)
	if err != nil {
		return nil
	}
	defer release()
	var removed []string
	for _, path := range Aside(program) {
		if os.Remove(path) == nil {
			removed = append(removed, path)
		}
	}
	return removed
}

// Discard deletes the backup or staged binary at path while it holds the backups lock (keepBackups), and leaves a file that cannot be
// deleted now, as one that a running process executes, for the caller to retry.
func Discard(path string) {
	release, err := keepBackups(context.Background(), path)
	if err != nil {
		return
	}
	defer release()
	os.Remove(path)
}
