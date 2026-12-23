package git

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// checkoutLocks are the lock files an interrupted git operation leaves in .git, each refusing every later command that needs it.
var checkoutLocks = []string{"shallow.lock", "index.lock", "HEAD.lock", "MERGE_HEAD.lock"}

// neverLocks are git helpers that run for a long time without ever holding a checkout's locks.
var neverLocks = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"credential-cache--daemon": true, "fsmonitor--daemon": true}
})

// valueOptions are git's global options that take a separate value before the subcommand.
var valueOptions = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"-C": true, "-c": true, "--git-dir": true, "--work-tree": true, "--namespace": true,
		"--config-env": true, "--super-prefix": true}
})

// locationEnv are the variables that point a git process at a repository other than its working folder.
var locationEnv = []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR"}

// RefLocks returns the lock files of git's ref transactions: packed-refs.lock and every refs/**/*.lock.
func RefLocks(gitDir string) []string {
	locks := []string{filepath.Join(gitDir, "packed-refs.lock")}
	var found []string
	filepath.WalkDir(filepath.Join(gitDir, "refs"), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(entry.Name(), ".lock") {
			found = append(found, path)
		}
		return nil
	})
	slices.Sort(found)
	return append(locks, found...)
}

// SweepLocks removes abandoned lock files under repo's .git: the checkout locks, the object-store locks, and the ref locks. A lock
// goes only when it is older than age (StaleAge when zero) and no git process is running; one that cannot be read or removed is
// skipped, since it may have been taken again between the check and the removal. It returns the removed paths.
func SweepLocks(repo string, age time.Duration) []string {
	gitDir := filepath.Join(repo, ".git")
	return sweep(gitDir, staleAfter(age), "git process running, skipping stale-lock sweep", func() []string {
		var paths []string
		for _, name := range slices.Concat(checkoutLocks, objectLocks) {
			paths = append(paths, filepath.Join(gitDir, filepath.FromSlash(name)))
		}
		return append(paths, RefLocks(gitDir)...)
	})
}

// staleAfter returns age, or StaleAge when age is zero.
func staleAfter(age time.Duration) time.Duration {
	if age <= 0 {
		return StaleAge
	}
	return age
}

// GitDir returns repo's git folder, following the gitdir pointer of a linked worktree or submodule checkout.
func GitDir(repo string) string {
	marker := filepath.Join(repo, ".git")
	if !fsx.IsFile(marker) {
		return marker
	}
	data, err := os.ReadFile(marker)
	if err != nil || !utf8.Valid(data) {
		return marker
	}
	pointer, ok := strings.CutPrefix(strings.TrimSpace(strings.TrimPrefix(string(data), "\xef\xbb\xbf")), "gitdir:")
	if !ok {
		return marker
	}
	dir := strings.TrimSpace(pointer)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repo, dir)
	}
	return filepath.Clean(dir)
}

// Owned proves that a run of the caller's own was killed while it held lock: given the lock's write time, it reports whether the
// caller's last run started before then ended unfinished with its processes gone. It is necessary but never sufficient, since a
// user's git may take the lock after that run died.
type Owned func(lock string, written time.Time) bool

// ReleaseDeadIndex drops repo's index.lock, whatever its age, when owned proves a killed run of the caller's left it and no git
// of any form works in the checkout. A killed git's index lock otherwise refuses every later merge, stash, and reset.
func ReleaseDeadIndex(repo string, owned Owned) bool {
	return len(releaseDead(repo, owned, func(gitDir string) []string { return []string{filepath.Join(gitDir, "index.lock")} })) > 0
}

// ReleaseDeadFetch drops the locks a killed fetch left, whatever their age: shallow.lock and the ref locks, which otherwise make
// every later fetch fail on the stranded ref. It needs the same two proofs as ReleaseDeadIndex and returns the removed paths.
func ReleaseDeadFetch(repo string, owned Owned) []string {
	return releaseDead(repo, owned, func(gitDir string) []string {
		return append([]string{filepath.Join(gitDir, "shallow.lock")}, RefLocks(gitDir)...)
	})
}

// releaseDead removes the candidate locks owned proves a killed run left, once no git works in the checkout. Anything that cannot
// be proven keeps every lock.
func releaseDead(repo string, owned Owned, candidates func(gitDir string) []string) []string {
	if owned == nil {
		return nil
	}
	gitDir := GitDir(repo)
	var locks []string
	for _, lock := range candidates(gitDir) {
		info, err := os.Stat(lock)
		if err == nil && info.Mode().IsRegular() && owned(lock, info.ModTime()) {
			locks = append(locks, lock)
		}
	}
	if len(locks) == 0 {
		return nil
	}
	if working, known := workingIn(placesOf(repo, gitDir)); working || !known {
		return nil
	}
	var released []string
	for _, lock := range locks {
		err := os.Remove(lock)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			// A lock still open in a live process cannot be removed on Windows; every later lock stays with it.
			log.Warn().Err(err).Msg("Could not release the dead git lock " + lock)
			break
		}
		released = append(released, lock)
		log.Info().Msg("Released a git lock left by a killed run: " + lock)
	}
	return released
}

// placesOf returns a checkout's folders as given and resolved, folded for comparison, so other processes' paths need not be
// resolved.
func placesOf(paths ...string) []string {
	var out []string
	for _, path := range paths {
		if abs, err := filepath.Abs(path); err == nil {
			out = append(out, fsx.Fold(filepath.Clean(abs)))
		}
		out = append(out, fsx.Fold(fsx.Resolved(path)))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// insidePlaces reports whether path is one of places or beneath one, by path components, so /x/repo-backup is not inside /x/repo.
func insidePlaces(path string, places []string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	folded := fsx.Fold(filepath.Clean(path))
	return slices.ContainsFunc(places, func(place string) bool { return fsx.Within(folded, place) })
}

// subcommand returns the subcommand a git argv runs: commit for git -C x -c k=v commit and for a dashed git-commit, or empty.
func subcommand(args []string) string {
	if len(args) == 0 || !program(args[0]) {
		return ""
	}
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.ReplaceAll(args[0], `\`, "/"))), ".exe")
	if sub, ok := strings.CutPrefix(name, "git-"); ok {
		return sub
	}
	valued := valueOptions()
	for i := 1; i < len(args); i++ {
		switch arg := args[i]; {
		case valued[arg]:
			i++
		case !strings.HasPrefix(arg, "-"):
			return arg
		}
	}
	return ""
}

// worksIn reports whether a git with this argv, working folder, and environment works in places: its working folder, a path
// argument (absolute, relative to its folder, or after --opt=), or a GIT_DIR-style variable lies inside one.
func worksIn(args []string, cwd string, env map[string]string, places []string) bool {
	inside := func(value string) bool {
		if value == "" {
			return false
		}
		if !filepath.IsAbs(value) {
			if cwd == "" {
				return false
			}
			value = filepath.Join(cwd, value)
		}
		return insidePlaces(value, places)
	}
	if cwd != "" && insidePlaces(cwd, places) {
		return true
	}
	for _, arg := range args[min(1, len(args)):] {
		if strings.HasPrefix(arg, "-") {
			_, arg, _ = strings.Cut(arg, "=")
		}
		if inside(arg) {
			return true
		}
	}
	return slices.ContainsFunc(locationEnv, func(key string) bool { return inside(env[key]) })
}
