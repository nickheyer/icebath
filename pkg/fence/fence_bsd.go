//go:build freebsd || netbsd || openbsd || dragonfly

package fence

import (
	"io/fs"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"

	"golang.org/x/sys/unix"
)

// holdsAll is true because the user-immutable flag holds kept paths against every process, this one included.
const holdsAll = true

// flagged manages the BSD user-immutable flag (UF_IMMUTABLE) on every kept file, kept folder, and
// entry inside a kept folder. While UF_IMMUTABLE is set, writes, creations, removals, and renames
// on those entries fail with EPERM for every process (including this process), and the flag persists
// across restarts until cleared.
//
// Ancestor directories such as $HOME and ~/.icebath are intentionally left unflagged: unlike Linux
// bind mounts or macOS file-write-unlink rules, UF_IMMUTABLE on a directory blocks all sibling file
// creations, removals, and renames inside that directory (which would break config.yaml, sessions.db,
// and normal user activity). UF_IMMUTABLE on the kept folder itself prevents renaming, deleting, or
// modifying the kept folder and everything inside it. Because the file owner can clear UF_IMMUTABLE
// with chflags, the skill sealer also inspects flags and re-applies them through Renew.
var flagged struct {
	sync.Mutex
	roots []string
	// Paths where UF_IMMUTABLE was temporarily cleared during an unarmed Writing() bracket.
	cleared []string
	// Active Writing() brackets in this process. Flags are not restored until this returns to 0.
	lifts int
	fault string
}

// flag sets or clears UF_IMMUTABLE on root and every non-symlink entry beneath it, returning the
// paths that actually changed. Flags are set bottom-up (children before parent directories)
// and cleared top-down (parent directories before children).
func flag(root string, on bool) []string {
	var entries []string
	filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		entries = append(entries, path)
		return nil
	})
	if on {
		slices.Reverse(entries)
	}
	var changed []string
	for _, path := range entries {
		if setFlag(path, on) {
			changed = append(changed, path)
		}
	}
	return changed
}

// setFlag sets or clears UF_IMMUTABLE on a single non-symlink entry and reports whether it changed.
func setFlag(path string, on bool) bool {
	var st unix.Stat_t
	if unix.Lstat(path, &st) != nil || st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return false
	}
	want := uint32(st.Flags) &^ UserImmutable
	if on {
		want |= UserImmutable
	}
	if want == uint32(st.Flags) {
		return false
	}
	if err := unix.Chflags(path, int(want)); err != nil {
		if on {
			flagged.fault = "Could not set the immutable flag on protected path " + path + ": " + err.Error() + "."
		}
		return false
	}
	return true
}

// mark sets UF_IMMUTABLE on every entry at and beneath paths. Caller must hold flagged.Mutex.
func mark(paths []string) {
	flagged.fault = ""
	for _, p := range paths {
		flag(p, true)
	}
	flagged.roots = slices.Clone(paths)
}

// apply clears UF_IMMUTABLE from removed paths and sets it on newly kept paths across all processes immediately, including commands
// started while nothing is kept.
func apply(paths []string, _ bool) bool {
	flagged.Lock()
	defer flagged.Unlock()
	for _, root := range flagged.roots {
		if !slices.Contains(paths, root) {
			flag(root, false)
		}
	}
	flagged.roots = slices.Clone(paths)
	if flagged.lifts == 0 {
		mark(paths)
	}
	return true
}

// start runs cmd directly because UF_IMMUTABLE enforces protection across all processes.
func start(cmd *exec.Cmd, _ []string) error { return cmd.Start() }

// lift clears UF_IMMUTABLE at, inside, and on flagged parent directories of among so this process can
// perform its own write, including when unarmed (such as a CLI editing or unlocking files flagged by a server).
// The returned cleanup function is idempotent via sync.OnceFunc.
func lift(paths, among []string) func() {
	hadPaths := len(paths) > 0
	flagged.Lock()
	flagged.lifts++
	record := func(cleared []string) {
		for _, p := range cleared {
			if !slices.Contains(flagged.cleared, p) {
				flagged.cleared = append(flagged.cleared, p)
			}
		}
	}
	for _, root := range paths {
		switch {
		case len(among) == 0 || slices.ContainsFunc(among, func(a string) bool { return within(root, a) }):
			record(flag(root, false))
		case slices.ContainsFunc(among, func(a string) bool { return within(a, root) }):
			for _, a := range among {
				if !within(a, root) {
					continue
				}
				for dir := filepath.Dir(a); within(dir, root); dir = filepath.Dir(dir) {
					if clear(dir) {
						record([]string{dir})
					}
				}
				record(flag(a, false))
			}
		}
	}
	// Also clear explicit targets in among that may have been flagged by another process when paths is empty or incomplete.
	for _, a := range among {
		if parent := filepath.Dir(a); parent != a && clear(parent) {
			record([]string{parent})
		}
		record(flag(a, false))
	}
	flagged.Unlock()

	return sync.OnceFunc(func() {
		nowPaths := held()
		isArmed := armed()
		flagged.Lock()
		defer flagged.Unlock()
		flagged.lifts--
		if flagged.lifts > 0 {
			return
		}
		cleared := flagged.cleared
		flagged.cleared = nil
		if isArmed {
			mark(nowPaths)
			return
		}
		// Restore bottom-up (children before parent directories) for paths still protected.
		slices.Sort(cleared)
		slices.Reverse(cleared)
		for _, p := range cleared {
			if !hadPaths || slices.ContainsFunc(nowPaths, func(k string) bool { return within(p, k) }) {
				setFlag(p, true)
			}
		}
	})
}

// clear removes UF_IMMUTABLE from a single entry and reports whether it was cleared.
func clear(path string) bool {
	return setFlag(path, false)
}

// renew reapplies UF_IMMUTABLE to any entries that lost the flag or were added since.
func renew(paths []string) {
	flagged.Lock()
	defer flagged.Unlock()
	if flagged.lifts == 0 {
		mark(paths)
	}
}

// halt has no background work to end on BSD, and the flags stay on disk as they do when this process exits.
func halt() {}

func state() State {
	flagged.Lock()
	defer flagged.Unlock()
	return State{Mode: Flags, Fault: flagged.fault}
}

// elevates reports true because file flags do not restrict privilege elevation.
func elevates() bool { return true }
