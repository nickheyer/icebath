package worktrees

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Runs git in the folder with the environment, this machine's variables alone when nil, stopped once the context ends
func run(ctx context.Context, dir string, env map[string]string, timeout time.Duration, args ...string) (*git.Result, error) {
	return git.Run(ctx, dir, env, timeout, nil, args...)
}

// Trimmed output of git in the folder and whether it exited zero. An error when it could not run
func output(ctx context.Context, dir string, timeout time.Duration, args ...string) (string, bool, error) {
	result, err := run(ctx, dir, nil, timeout, args...)
	if err != nil {
		return "", false, err
	}
	if result.Code != 0 {
		return "", false, nil
	}
	return strings.TrimSpace(result.Stdout), true, nil
}

// Runs git to its end, any failure logged at debug under the note
func quiet(dir string, env map[string]string, timeout time.Duration, note string, args ...string) {
	if _, err := run(context.Background(), dir, env, timeout, args...); err != nil && note != "" {
		log.Debug().Err(err).Msg(note)
	}
}

// Environment of git runs that stay in the repository, never prompting, paging or reading the user's config: this machine's variables
// alone, which a run of no remote needs no more of
func plain() map[string]string { return git.Env(context.Background(), nil) }

// Entries of the repository's .worktreeinclude, the files copied and folders linked into every tree made of it
func includes(repo string) []string {
	path := filepath.Join(repo, ".worktreeinclude")
	if !fsx.IsFile(path) {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var entries []string
	for line := range strings.Lines(strings.TrimPrefix(strings.ToValidUTF8(string(data), "�"), bom)) {
		if entry := strings.TrimSpace(line); entry != "" && !strings.HasPrefix(entry, "#") {
			entries = append(entries, entry)
		}
	}
	return entries
}

// Byte order mark a text file may start with
const bom = "\xef\xbb\xbf"

// Copies the files and links the folders .worktreeinclude names into the tree, an entry leaving the repository or the tree skipped
func copyIncludes(repo, tree string) {
	entries := includes(repo)
	if len(entries) == 0 {
		return
	}
	repoReal, treeReal := fsx.Resolved(repo), fsx.Resolved(tree)
	for _, entry := range entries {
		src, dst := filepath.Join(repo, entry), filepath.Join(tree, entry)
		srcReal := fsx.Resolved(src)
		if !fsx.Within(srcReal, repoReal) {
			log.Warn().Msg("Skipping .worktreeinclude entry outside repo root: " + entry)
			continue
		}
		if !fsx.Within(fsx.Resolved(dst), treeReal) {
			log.Warn().Msg("Skipping .worktreeinclude entry that escapes worktree: " + entry)
			continue
		}
		info, err := os.Stat(src)
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() {
			if err := os.MkdirAll(filepath.Dir(dst), 0o777); err == nil {
				err = fsx.Copy(src, dst)
			}
			if err != nil {
				log.Debug().Err(err).Msg("Error copying .worktreeinclude entries")
				return
			}
			continue
		}
		if !info.IsDir() || fsx.Lexists(dst) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o777); err != nil {
			log.Debug().Err(err).Msg("Error copying .worktreeinclude entries")
			return
		}
		if err := os.Symlink(srcReal, dst); err != nil {
			if runtime.GOOS != "windows" {
				log.Debug().Err(err).Msg("Error copying .worktreeinclude entries")
				return
			}
			log.Info().Err(err).Msg(".worktreeinclude: symlink failed, falling back to a copy on Windows.")
			if err := copyTree(srcReal, dst); err != nil {
				log.Warn().Str("from", src).Str("to", dst).Err(err).Msg(".worktreeinclude: copy fallback also failed")
			}
		}
	}
}

// Copies a folder and what it holds, links copied as links, into a folder that may be there already
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case d.IsDir():
			return os.MkdirAll(target, 0o777)
		}
		return fsx.Copy(path, target)
	})
}

// Entries of .worktreeinclude the tree holds as links back to the same entry of the main checkout, untracked yet no work
func includeLinks(tree, repo string) map[string]bool {
	links := map[string]bool{}
	for _, entry := range includes(repo) {
		dst := filepath.Join(tree, entry)
		if info, err := os.Lstat(dst); err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		a, errA := filepath.EvalSymlinks(dst)
		b, errB := filepath.EvalSymlinks(filepath.Join(repo, entry))
		if errA == nil && errB == nil && a == b {
			links[strings.TrimRight(filepath.ToSlash(filepath.Clean(entry)), "/")] = true
		}
	}
	return links
}

// Trunk of a repository without remote branches: main or master, otherwise the branch of its main checkout. Empty when none
func localTrunk(ctx context.Context, path string, timeout time.Duration) (string, error) {
	for _, name := range []string{"main", "master"} {
		out, ok, err := output(ctx, path, timeout, "rev-parse", "--verify", "--quiet", "refs/heads/"+name)
		if err != nil {
			return "", err
		}
		if ok && out != "" {
			return name, nil
		}
	}
	listing, _, err := output(ctx, path, timeout, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(listing, "\n\n")
	for line := range strings.Lines(first) {
		if branch, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "branch refs/heads/"); ok {
			return strings.TrimSpace(branch), nil
		}
	}
	return "", nil
}

// Ref merged work is judged against: the trunk of origin, or the local trunk of a repository with no remote branches. Empty when nothing
// compares
func mergeBase(ctx context.Context, path string, timeout time.Duration) (string, error) {
	for _, candidate := range []string{"origin/HEAD", "origin/main", "origin/master"} {
		out, ok, err := output(ctx, path, timeout, "rev-parse", "--verify", "--quiet", candidate)
		if err != nil {
			return "", err
		}
		if ok && out != "" {
			return candidate, nil
		}
	}
	remotes, ok, err := output(ctx, path, timeout, "for-each-ref", "--format=%(refname)", "refs/remotes")
	if err != nil {
		return "", err
	}
	if ok && remotes == "" {
		return localTrunk(ctx, path, timeout)
	}
	return "", nil
}

// Unpushed reports whether the tree's branch has commits that are missing from every remote branch, or from the trunk when there are no
// remotes. It returns true when git can't tell
func Unpushed(tree string, timeout time.Duration) bool {
	return unpushed(context.Background(), tree, timeout)
}

// unpushed is Unpushed with a context: its git runs stop when the context ends
func unpushed(ctx context.Context, tree string, timeout time.Duration) bool {
	remotes, ok, err := output(ctx, tree, timeout, "for-each-ref", "--format=%(refname)", "refs/remotes")
	if err != nil || !ok {
		return true
	}
	against := []string{"--remotes"}
	if remotes == "" {
		trunk, err := localTrunk(ctx, tree, timeout)
		if err != nil || trunk == "" {
			return true
		}
		against = []string{trunk}
	}
	commits, ok, err := output(ctx, tree, timeout, append([]string{"log", "--oneline", "HEAD", "--not"}, against...)...)
	return err != nil || !ok || commits != ""
}

// Whether the tree holds staged, unstaged or untracked changes, or edits git was told to overlook. true when git can't tell. Links back to
// the main checkout that .worktreeinclude made are no change
func Dirty(tree, repo string, timeout time.Duration) bool {
	ctx := context.Background()
	env := repoEnv(ctx, tree)
	if env == nil {
		return true
	}
	result, err := run(ctx, tree, env, timeout, "status", "--porcelain", "-z", "--untracked-files=normal")
	if err != nil || result.Code != 0 {
		return true
	}
	var entries []string
	for _, entry := range strings.Split(result.Stdout, "\x00") {
		if entry != "" {
			entries = append(entries, entry)
		}
	}
	if len(entries) == 0 {
		edits, err := hiddenEdits(ctx, tree, nil)
		return err != nil || len(edits) > 0
	}
	links := includeLinks(tree, repo)
	for _, entry := range entries {
		if !strings.HasPrefix(entry, "?? ") || !links[strings.TrimRight(entry[3:], "/")] {
			return true
		}
	}
	return false
}

// Whether the repository is a shallow clone, whose push state can't be told. false when git can't tell
func Shallow(ctx context.Context, repo string, timeout time.Duration) bool {
	out, ok, err := output(ctx, repo, timeout, "rev-parse", "--is-shallow-repository")
	return err == nil && ok && out == "true"
}

// Fetches the whole history of a shallow clone in the environment of the profile's remote runs without its file contents, or with them
// when the remote refuses filters, so whether a tree's commits were pushed can be told: whether the clone is shallow no more. The fetch
// runs to its end or its timeout whoever asked for it, as a fetch stopped partway leaves locks behind in the repository
func deepen(repo string, env map[string]string, timeout time.Duration) bool {
	ctx := context.Background()
	if !Shallow(ctx, repo, 5*time.Second) {
		return true
	}
	remotes, ok, err := output(ctx, repo, 10*time.Second, "remote")
	if err != nil {
		log.Debug().Err(err).Msg("Deepening shallow repo failed (non-fatal)")
		return false
	}
	names := git.Lines(remotes)
	if !ok || len(names) == 0 {
		return false
	}
	remote := names[0]
	if slices.Contains(names, "origin") {
		remote = "origin"
	}
	defer git.MarkPromisor(repo)
	for _, extra := range [][]string{{"--filter=blob:none"}, nil} {
		result, err := run(ctx, repo, env, timeout, append([]string{"fetch", remote, "--unshallow"}, extra...)...)
		if err != nil {
			log.Debug().Err(err).Msg("Deepening shallow repo failed (non-fatal)")
			return false
		}
		if result.Code == 0 {
			break
		}
		stderr := strings.TrimSpace(result.Stderr)
		log.Debug().
			Msg(strings.TrimSpace("git fetch --unshallow "+strings.Join(extra, " ")) + " failed: " + stderr[max(0, len(stderr)-500):])
	}
	deepened := !Shallow(ctx, repo, 5*time.Second)
	if deepened {
		log.Info().Str("repo", repo).Msg("Deepened shallow clone so worktree cleanup can verify push state")
	}
	return deepened
}

// Verdicts of whether a branch's commits are all upstream, kept on disk between runs, in the order they were reached
type verdicts struct {
	mu   sync.Mutex
	path string
	keys []string
	vals map[string]bool
	// A verdict was added or changed since the file was read, so what the file holds differs from what it would be written with
	changed bool
	// The history the verdicts of commits upstream are reached on is a shallow clone's, too short for them to be kept. Set before the
	// verdicts are reached and never changed while they are
	frozen bool
}

// Verdicts kept on disk
const verdictsMax = 1000

func (v *verdicts) get(key string) (bool, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	verdict, ok := v.vals[key]
	return verdict, ok
}

func (v *verdicts) set(key string, verdict bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	held, ok := v.vals[key]
	if !ok {
		v.keys = append(v.keys, key)
	}
	if !ok || held != verdict {
		v.changed = true
	}
	v.vals[key] = verdict
}

// One verdict as the cache file keeps it
type verdict struct {
	Key    string `json:"key"`
	Merged bool   `json:"merged"`
}

// Verdicts the profile keeps, none when the file is missing or broken
func loadVerdicts(cfg *config.Config) *verdicts {
	v := &verdicts{path: filepath.Join(profileDir(cfg), "cache", "worktree_merge_verdicts.json"), vals: map[string]bool{}}
	var saved struct {
		Verdicts []verdict `json:"verdicts"`
	}
	if data, err := os.ReadFile(v.path); err == nil && json.Unmarshal(data, &saved) == nil {
		for _, entry := range saved.Verdicts {
			v.set(entry.Key, entry.Merged)
		}
	}
	v.changed = false
	return v
}

// Keeps the newest verdicts when one was added or changed since the file was read, never failing the caller
func (v *verdicts) save() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.changed {
		return
	}
	saved := struct {
		Version  int       `json:"version"`
		Verdicts []verdict `json:"verdicts"`
	}{Version: 1}
	for _, key := range v.keys[max(0, len(v.keys)-verdictsMax):] {
		saved.Verdicts = append(saved.Verdicts, verdict{key, v.vals[key]})
	}
	data, err := json.MarshalIndent(saved, "", " ")
	if err == nil {
		err = fsx.Write(v.path, data, 0o600)
	}
	if err != nil {
		log.Debug().Err(err).Msg("Could not persist worktree merge cache")
		return
	}
	v.changed = false
}

// Whether every commit of the tree's branch not upstream is the same change as one that is, judged by git cherry for branches at most
// the given count ahead. The verdict kept by the commits it was made for, unless it was reached on a shallow clone's history
func allMerged(ctx context.Context, tree string, timeout time.Duration, ahead int, cache *verdicts) bool {
	base, err := mergeBase(ctx, tree, timeout)
	if err != nil || base == "" {
		return false
	}
	key := ""
	if cache != nil {
		revs, _, err := output(ctx, tree, timeout, "rev-parse", base+"^{commit}", "HEAD^{commit}")
		if err != nil {
			return false
		}
		if shas := strings.Fields(revs); len(shas) == 2 {
			key = fmt.Sprintf("%s..%s:%d", shas[0], shas[1], ahead)
			if merged, ok := cache.get(key); ok {
				return merged
			}
		}
	}
	keep := func(merged bool) bool {
		if cache != nil && key != "" && !cache.frozen {
			cache.set(key, merged)
		}
		return merged
	}
	counted, ok, err := output(ctx, tree, timeout, "rev-list", "--count", base+"..HEAD")
	if err != nil || !ok {
		return false
	}
	n, err := strconv.Atoi(cmp.Or(counted, "0"))
	switch {
	case err != nil:
		return false
	case n == 0:
		return keep(true)
	case n > ahead:
		return keep(false)
	}
	cherry, err := run(ctx, tree, nil, timeout, "cherry", base, "HEAD")
	if err != nil || cherry.Code != 0 {
		return false
	}
	lines := git.Lines(cherry.Stdout)
	return keep(len(lines) > 0 && !slices.ContainsFunc(lines, func(line string) bool { return !strings.HasPrefix(line, "-") }))
}

// Branch the tree has checked out, empty when it is detached or git fails
func currentBranch(ctx context.Context, tree string, timeout time.Duration) string {
	branch, ok, err := output(ctx, tree, timeout, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || !ok || branch == "HEAD" {
		return ""
	}
	return branch
}

// Whether the pull request of the tree's branch was merged on GitHub, asked of the gh command in the environment, the profile's with its
// GitHub token. Only a merged verdict is kept
func prMerged(tree string, env map[string]string, timeout time.Duration, cache *verdicts) bool {
	branch := currentBranch(context.Background(), tree, timeout)
	if branch == "" {
		return false
	}
	key := ""
	if cache != nil {
		sha, _, err := output(context.Background(), tree, timeout, "rev-parse", "HEAD")
		if err != nil {
			return false
		}
		if sha != "" {
			key = "pr-merged:" + branch + ":" + sha
			if merged, ok := cache.get(key); ok && merged {
				return true
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, packages.Lookup("gh", env), "pr", "list", "--head", branch, "--state", "merged", "--json", "number", "--limit", "1")
	cmd.Dir = tree
	cmd.Env = proc.Environ(env)
	proc.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	var prs []any
	if text := strings.TrimSpace(string(out)); text != "" && json.Unmarshal([]byte(text), &prs) != nil {
		return false
	}
	merged := len(prs) > 0
	if merged && cache != nil && key != "" {
		cache.set(key, true)
	}
	return merged
}

// Every branch of origin with the commit it is at, from one ls-remote in the environment of the profile's remote runs. nil when origin
// can't be read
func remoteHeads(ctx context.Context, repo string, env map[string]string, timeout time.Duration) map[string]string {
	result, err := run(ctx, repo, env, timeout, "ls-remote", "--heads", "origin")
	if err != nil || result.Code != 0 {
		return nil
	}
	heads := map[string]string{}
	for line := range strings.Lines(result.Stdout) {
		sha, name, ok := strings.Cut(strings.TrimRight(line, "\r\n"), "\t")
		if branch, isHead := strings.CutPrefix(name, "refs/heads/"); ok && isHead {
			heads[strings.TrimSpace(branch)] = strings.TrimSpace(sha)
		}
	}
	return heads
}

// How long origin's branches as a read of the worktrees found them answer the reads that follow before origin is asked again
const headsFresh = 30 * time.Second

// Origin's branches of each repository as the reads of the worktrees found them lately, by the repository and the profile whose
// environment asked, so a page opened or refreshed again soon asks origin once. A prune asks origin itself
type origins struct {
	mu   sync.Mutex
	kept map[string]*origin
}

// Origin's branches of one repository as last read, nil when origin could not be read, and when that read began. Or the read under way
type origin struct {
	heads map[string]string
	at    time.Time
	// Closed once the read under way ends, nil while none is
	reading chan struct{}
}

// Origin's branches of the key as a read begun within headsFresh found them, otherwise as read finds them, one read at a time for a key:
// a caller that finds a read under way waits for it for as long as its own context lasts. A read cut short by its context is not kept,
// and reads older than headsFresh are let go of as each read ends. The map is shared, so no caller changes it
func (o *origins) get(ctx context.Context, key string, read func() map[string]string) map[string]string {
	for {
		o.mu.Lock()
		if o.kept == nil {
			o.kept = map[string]*origin{}
		}
		kept := o.kept[key]
		switch {
		case kept != nil && kept.reading != nil:
			wait := kept.reading
			o.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil
			}
		case kept != nil && time.Since(kept.at) < headsFresh:
			heads := kept.heads
			o.mu.Unlock()
			return heads
		}
		reading := make(chan struct{})
		o.kept[key] = &origin{reading: reading}
		o.mu.Unlock()
		began := time.Now()
		heads := read()
		o.mu.Lock()
		if ctx.Err() == nil {
			o.kept[key] = &origin{heads: heads, at: began}
		} else {
			delete(o.kept, key)
		}
		for name, other := range o.kept {
			if other.reading == nil && time.Since(other.at) >= headsFresh {
				delete(o.kept, name)
			}
		}
		o.mu.Unlock()
		close(reading)
		return heads
	}
}

// Whether the tree's branch is exactly where origin has it
func pushedExact(ctx context.Context, tree string, heads map[string]string, timeout time.Duration) bool {
	branch := currentBranch(ctx, tree, timeout)
	if len(heads) == 0 || branch == "" || heads[branch] == "" {
		return false
	}
	head, ok, err := output(ctx, tree, timeout, "rev-parse", "HEAD")
	return err == nil && ok && head == heads[branch]
}

// Environment of git runs that stay in one repository, this machine's variables alone, that also turns off its filter drivers. nil when
// they can't be found with certainty. Under a context that remembers, the repository's config is read once for all the work done under it
func repoEnv(ctx context.Context, dir string) map[string]string { return git.RepoEnv(ctx, nil, dir) }
