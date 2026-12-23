package terminal

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// ScratchIdle is how long a scratch entry stays untouched before the prune removes it.
const ScratchIdle = 24 * time.Hour

// scratchEvery is how often the host looks at the scratch folders, and the least time between two prunes of one folder.
const scratchEvery = time.Hour

// Timestamp file tracking the last hourly scratch prune.
const scratchStamp = ".last_prune"

// Scratch returns the profile's scratch directory for TMPDIR, making it when it is missing. The terminal host prunes its idle entries
// (Upkeep). Returns "" on failure.
func Scratch(dir string) string {
	scratch := filepath.Join(dir, "cache", "scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return ""
	}
	return scratch
}

// Upkeep prunes the idle entries in the scratch folder of every profile, at once and then every hour, until the host closes. Close
// stops a prune that runs and waits for it. A folder is pruned at most once an hour, also across restarts, which the stamp it keeps
// tells. Repeated calls do nothing.
func (t *Terminal) Upkeep() {
	t.mu.Lock()
	if t.upkept {
		t.mu.Unlock()
		return
	}
	t.upkept = true
	t.mu.Unlock()
	t.teardown.Go(func() {
		tick := time.NewTicker(scratchEvery)
		defer tick.Stop()
		for t.ctx.Err() == nil {
			t.pruneScratch(t.ctx)
			select {
			case <-t.ctx.Done():
			case <-tick.C:
			}
		}
	})
}

// pruneScratch prunes the scratch folder of every profile that has one and was not pruned within the hour, until ctx ends.
func (t *Terminal) pruneScratch(ctx context.Context) {
	entries, err := os.ReadDir(filepath.Dir(t.config.ProfileDir("default")))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.IsDir() || !config.Named(entry.Name()) {
			continue
		}
		scratch := filepath.Join(t.config.ProfileDir(entry.Name()), "cache", "scratch")
		stamp := filepath.Join(scratch, scratchStamp)
		if st, err := os.Stat(stamp); err == nil && time.Since(st.ModTime()) < scratchEvery {
			continue
		}
		// The stamp cannot be written in a folder that is missing, so a profile that never used its scratch folder gets none.
		if touch(stamp) == nil {
			PruneIdle(ctx, scratch, ScratchIdle, map[string]bool{scratchStamp: true})
		}
	}
}

func touch(path string) error {
	now := time.Now()
	if os.Chtimes(path, now, now) == nil {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// PruneIdle removes entries in root unmodified for idle, skipping entries in skip and active process working directories. It stops
// before the next entry once ctx ends, and returns how many entries it removed.
func PruneIdle(ctx context.Context, root string, idle time.Duration, skip map[string]bool) int {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-idle)
	busy := workingDirs()
	removed := 0
	for _, entry := range entries {
		if ctx.Err() != nil {
			break
		}
		path := filepath.Join(root, entry.Name())
		if skip[entry.Name()] || touchedSince(path, cutoff) || inside(busy, path) {
			continue
		}
		if os.RemoveAll(path) == nil {
			removed++
		}
	}
	return removed
}

// Usage returns the bytes the files under root take, counting a link as itself, or what it counted when ctx ended. An unreadable part
// counts as nothing.
func Usage(ctx context.Context, root string) int64 {
	var total int64
	filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return fs.SkipAll
		}
		if err != nil || entry.IsDir() {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// StuckEntry is a scratch entry the idle prune cannot remove as this user.
type StuckEntry struct {
	Name string
	// The folder inside it that refuses the removal, and why.
	Why string
}

// Stuck returns the entries of the scratch folder root that are idle enough to prune but hold a folder this user cannot empty or read,
// usually root-owned output a container left in a bind mount, so every prune leaves them in place.
func Stuck(ctx context.Context, root string) []StuckEntry {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	cutoff := time.Now().Add(-ScratchIdle)
	var stuck []StuckEntry
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		if entry.Name() == scratchStamp || !entry.IsDir() || touchedSince(path, cutoff) {
			continue
		}
		if why := blocker(ctx, path); why != "" {
			stuck = append(stuck, StuckEntry{Name: entry.Name(), Why: why})
		}
	}
	return stuck
}

// blocker returns why this user cannot remove the folder at root, naming the first folder inside it that refuses, or "".
func blocker(ctx context.Context, root string) string {
	why := ""
	filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case ctx.Err() != nil:
			return fs.SkipAll
		case err != nil && errors.Is(err, fs.ErrPermission):
			why = path + " cannot be read by this user"
			return fs.SkipAll
		case err != nil || !entry.IsDir():
			return nil
		}
		info, err := entry.Info()
		if err != nil || !lockedDir(info) {
			return nil
		}
		// An empty folder of another user still goes, since removing it only takes the right to change its parent.
		if held, err := os.ReadDir(path); err == nil && len(held) == 0 {
			return fs.SkipDir
		}
		why = path + " belongs to another user, so what it holds cannot be deleted"
		return fs.SkipAll
	})
	return why
}

// touchedSince reports whether path or any entry under it has a modification time at or after cutoff.
func touchedSince(path string, cutoff time.Time) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.ModTime().Before(cutoff) {
		return true
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return false
	}
	for stack := []string{path}; len(stack) > 0; {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, err := os.ReadDir(current)
		if err != nil {
			return true
		}
		for _, entry := range entries {
			full := filepath.Join(current, entry.Name())
			st, err := os.Lstat(full)
			if err != nil {
				return true
			}
			if !st.ModTime().Before(cutoff) && !(linkCount(st) > 1 && st.Mode().IsRegular()) {
				return true
			}
			if st.IsDir() && st.Mode()&os.ModeSymlink == 0 {
				stack = append(stack, full)
			}
		}
	}
	return false
}

// workingDirs returns the current working directories of visible running processes.
func workingDirs() []string {
	if runtime.GOOS != "linux" && runtime.GOOS != "android" {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var dirs []string
	for _, entry := range entries {
		if cwd, err := os.Readlink(filepath.Join("/proc", entry.Name(), "cwd")); err == nil {
			dirs = append(dirs, cwd)
		}
	}
	return dirs
}

// inside reports whether any directory in dirs equals or lies inside path.
func inside(dirs []string, path string) bool {
	for _, dir := range dirs {
		if fsx.Within(dir, path) {
			return true
		}
	}
	return false
}

// Matches background job tracking files (.log, .pid, .exit) grouped by job ID.
var jobFiles = lazyRegexp(`^(icebath_bg_[A-Za-z0-9_-]+)\.(log|pid|exit)$`)

// PruneTemp removes idle entries in root, evaluating each background job's .log, .pid, and .exit files together by their newest timestamp.
func PruneTemp(root string, idle time.Duration) int {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-idle)
	newest := map[string]time.Time{}
	files := jobFiles()
	for _, entry := range entries {
		if m := files.FindStringSubmatch(entry.Name()); m != nil {
			if st, err := os.Lstat(filepath.Join(root, entry.Name())); err == nil && st.ModTime().After(newest[m[1]]) {
				newest[m[1]] = st.ModTime()
			}
		}
	}
	removed := 0
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		if m := files.FindStringSubmatch(entry.Name()); m != nil {
			if !newest[m[1]].Before(cutoff) {
				continue
			}
		} else if touchedSince(path, cutoff) {
			continue
		}
		os.RemoveAll(path)
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			removed++
		}
	}
	return removed
}
