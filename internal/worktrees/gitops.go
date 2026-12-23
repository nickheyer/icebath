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
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// run executes git in dir with env, defaulting to the process environment when env is nil.
func run(ctx context.Context, dir string, env map[string]string, timeout time.Duration, args ...string) (*git.Result, error) {
	return git.Run(ctx, dir, env, timeout, nil, args...)
}

// output executes git and returns trimmed stdout and whether the exit code was zero. It is for object names, counts and flags: a ref,
// branch or remote name is read with run and printed, since trimming Unicode spaces would turn it into another name.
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

// printed splits git output into non-empty lines while trimming only line terminators, preserving trailing spaces in ref, branch, or
// remote names.
func printed(out string) []string {
	var found []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSuffix(line, "\r"); line != "" {
			found = append(found, line)
		}
	}
	return found
}

// nameable reports whether a ref, branch, or file name read from git can be passed back safely. Non-UTF-8 bytes in git output are
// replaced with U+FFFD, so names containing U+FFFD are never deleted, checked out, or archived.
func nameable(name string) bool { return !strings.ContainsRune(name, utf8.RuneError) }

// quiet runs git to completion and logs any error at debug level.
func quiet(dir string, env map[string]string, timeout time.Duration, note string, args ...string) {
	if _, err := run(context.Background(), dir, env, timeout, args...); err != nil && note != "" {
		log.Debug().Err(err).Msg(note)
	}
}

// plain returns a non-interactive git environment without user config for local commands.
func plain() map[string]string { return git.Env(context.Background(), nil) }

// includes parses non-empty, non-comment entries from repo's .worktreeinclude file.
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

// UTF-8 byte order mark.
const bom = "\xef\xbb\xbf"

// copyIncludes copies regular files and symlinks directories listed in .worktreeinclude into tree, skipping entries escaping repo or tree.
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
			// A copy failure must reach the check below, so the folder error and the copy error share one variable.
			if err = os.MkdirAll(filepath.Dir(dst), 0o777); err == nil {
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

// copyTree recursively copies src into dst, preserving symlinks when possible and falling back to copying regular targets inside src.
func copyTree(src, dst string) error {
	srcReal := fsx.Resolved(src)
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
			if err := os.Symlink(link, target); err != nil {
				resolved, rerr := fsx.Real(path)
				if rerr == nil && fsx.Within(resolved, srcReal) {
					if info, serr := os.Stat(resolved); serr == nil && info.Mode().IsRegular() {
						if cerr := fsx.Copy(resolved, target); cerr != nil {
							log.Debug().Str("path", path).Str("target", resolved).Err(cerr).Msg("Skipping symlink target that could not be copied during worktree copy")
						}
						return nil
					}
				}
				log.Debug().Str("path", path).Str("link", link).Err(err).Msg("Skipping symlink that could not be recreated during worktree copy")
			}
			return nil
		case d.IsDir():
			return os.MkdirAll(target, 0o777)
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		return fsx.Copy(path, target)
	})
}

// includeLinks returns normalized paths of .worktreeinclude symlinks in tree pointing back to repo.
func includeLinks(tree, repo string) map[string]bool {
	links := map[string]bool{}
	for _, entry := range includes(repo) {
		dst := filepath.Join(tree, entry)
		if info, err := os.Lstat(dst); err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		a, errA := fsx.Real(dst)
		b, errB := fsx.Real(filepath.Join(repo, entry))
		if errA == nil && errB == nil && a == b {
			links[strings.TrimRight(filepath.ToSlash(filepath.Clean(entry)), "/")] = true
		}
	}
	return links
}

// localTrunk returns the full ref for main, master, or the main worktree's branch in repos without remotes, avoiding tag collisions.
// Detached main worktrees, Claimed branches (which icebath auto-deletes), and non-UTF-8 branch names (see nameable) return "".
func localTrunk(ctx context.Context, path string, timeout time.Duration) (string, error) {
	for _, name := range []string{"refs/heads/main", "refs/heads/master"} {
		out, ok, err := output(ctx, path, timeout, "rev-parse", "--verify", "--quiet", name)
		if err != nil {
			return "", err
		}
		if ok && out != "" {
			return name, nil
		}
	}
	listing, err := run(ctx, path, nil, timeout, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	if listing.Code != 0 {
		return "", nil
	}
	first, _, _ := strings.Cut(listing.Stdout, "\n\n")
	for _, line := range printed(first) {
		if branch, ok := strings.CutPrefix(line, "branch refs/heads/"); ok && !Claimed(branch) && nameable(branch) {
			return "refs/heads/" + branch, nil
		}
	}
	return "", nil
}

// mergeBase returns the full origin trunk ref, or the local trunk ref when no remotes exist, avoiding short-name tag collisions.
func mergeBase(ctx context.Context, path string, timeout time.Duration) (string, error) {
	for _, candidate := range []string{"refs/remotes/origin/HEAD", "refs/remotes/origin/main", "refs/remotes/origin/master"} {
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

// Unpushed reports whether tree has commits absent from all remote branches (or local trunk when no remotes exist). Returns true if unknown.
func Unpushed(tree string, timeout time.Duration) bool {
	return unpushed(context.Background(), tree, timeout)
}

// unpushed is the context-aware implementation of Unpushed.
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
	// The closing -- keeps a file named HEAD in the tree from making the revision ambiguous, which git refuses.
	commits, ok, err := output(ctx, tree, timeout, git.LogArgs(slices.Concat([]string{"--oneline", "HEAD", "--not"}, against, []string{"--"})...)...)
	return err != nil || !ok || commits != ""
}

// Dirty reports whether tree has staged, unstaged, untracked, or hidden index changes (excluding .worktreeinclude symlinks). Returns true if unknown.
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

// Shallow reports whether repo is a shallow clone.
func Shallow(ctx context.Context, repo string, timeout time.Duration) bool {
	out, ok, err := output(ctx, repo, timeout, "rev-parse", "--is-shallow-repository")
	return err == nil && ok && out == "true"
}

// deepen fetches full history for a shallow clone (using --filter=blob:none when supported) so push state can be verified.
// Runs uncanceled to avoid leaving git locks.
func deepen(repo string, env map[string]string, timeout time.Duration) bool {
	ctx := context.Background()
	env = git.RepoEnv(ctx, env, repo)
	if env == nil {
		return false
	}
	if !Shallow(ctx, repo, 5*time.Second) {
		return true
	}
	remotes, err := run(ctx, repo, nil, 10*time.Second, "remote")
	if err != nil {
		log.Debug().Err(err).Msg("Deepening shallow repo failed (non-fatal)")
		return false
	}
	names := printed(remotes.Stdout)
	if remotes.Code != 0 || len(names) == 0 {
		return false
	}
	remote := names[0]
	if slices.Contains(names, "origin") {
		remote = "origin"
	}
	// Skip option-like remote names from untrusted repository config so git never parses the remote name as a flag.
	if git.OptionLike(remote) {
		log.Debug().Str("remote", remote).Msg("Skipping shallow clone deepen: remote name starts with a dash")
		return false
	}
	defer git.MarkPromisor(repo)
	for _, extra := range [][]string{{"--filter=blob:none"}, nil} {
		result, err := run(ctx, repo, env, timeout, git.FetchArgs(slices.Concat([]string{"--unshallow"}, extra, []string{"--", remote})...)...)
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

// verdicts caches branch merge-check results on disk.
type verdicts struct {
	mu   sync.Mutex
	path string
	keys []string
	vals map[string]bool
	// True when an entry was added or modified since loading
	changed bool
	// True when operating on a shallow clone where verdicts must not be persisted
	frozen bool
}

// Maximum cached merge verdicts retained on disk.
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

// Single cached merge-check verdict.
type verdict struct {
	Key    string `json:"key"`
	Merged bool   `json:"merged"`
}

// loadVerdicts loads the cached merge verdicts for the profile.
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

// save persists modified merge verdicts to disk, ignoring write errors.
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

// allMerged reports whether all commits on tree's branch (up to ahead commits) match upstream changes via git cherry.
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
	counted, ok, err := output(ctx, tree, timeout, "rev-list", "--count", base+"..HEAD", "--")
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
	matched := cherryMatched(lines)
	if len(lines) == 0 || len(matched) < len(lines) {
		return keep(false)
	}
	changes, err := run(ctx, tree, nil, timeout, changeLog(matched)...)
	if err != nil || changes.Code != 0 {
		return false
	}
	return keep(cherryLacking(lines, changes.Stdout) == 0)
}

// cherryMatched returns the commits git cherry marks with -, which carry a change upstream already has.
func cherryMatched(lines []string) []string {
	var out []string
	for _, line := range lines {
		if commit, ok := strings.CutPrefix(line, "- "); ok {
			out = append(out, commit)
		}
	}
	return out
}

// changeLog returns the git arguments that list commits, each as a NUL and its name followed by the files it changes.
func changeLog(commits []string) []string {
	return git.LogArgs(slices.Concat([]string{"--no-walk=unsorted", "--format=%x00%H", "--name-only"}, commits, []string{"--"})...)
}

// cherryLacking counts commits from git cherry not present upstream: all "+" commits, plus any "-" commits that modify no files
// according to changes (from changeLog). Because git compares patches, empty commits match any other empty commit regardless of message.
func cherryLacking(lines []string, changes string) int {
	changing := map[string]bool{}
	for _, entry := range strings.Split(changes, "\x00") {
		commit, files, _ := strings.Cut(entry, "\n")
		if strings.TrimSpace(files) != "" {
			changing[strings.TrimSpace(commit)] = true
		}
	}
	lacking := 0
	for _, line := range lines {
		if commit, ok := strings.CutPrefix(line, "- "); !ok || !changing[commit] {
			lacking++
		}
	}
	return lacking
}

// currentBranch returns tree's checked-out branch name verbatim, or "" if detached, unknown, or not valid UTF-8.
// Reads the full ref to avoid ambiguity with a tag sharing the same name.
func currentBranch(ctx context.Context, tree string, timeout time.Duration) string {
	result, err := run(ctx, tree, nil, timeout, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || result.Code != 0 {
		return ""
	}
	branch, attached := strings.CutPrefix(strings.TrimRight(result.Stdout, "\r\n"), "refs/heads/")
	if !attached || !nameable(branch) {
		return ""
	}
	return branch
}

// prMerged reports via gh whether a merged GitHub pull request from tree's branch carried tree's HEAD: the request's head commit is
// HEAD or descends from it, so every local commit reached the base branch. A request merged before later local commits does not count.
func prMerged(tree string, env map[string]string, timeout time.Duration, cache *verdicts) bool {
	ctx := context.Background()
	branch := currentBranch(ctx, tree, timeout)
	if branch == "" {
		return false
	}
	head := headOf(ctx, tree, timeout)
	if head == "" {
		return false
	}
	key := "pr-merged:" + branch + ":" + head
	if cache != nil {
		if merged, ok := cache.get(key); ok && merged {
			return true
		}
	}
	listing, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(listing, packages.Lookup("gh", env), "pr", "list", "--head="+branch, "--state=merged", "--json=headRefOid",
		"--limit=50")
	cmd.Dir = tree
	cmd.Env = proc.Environ(env)
	proc.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	var prs []struct {
		Head string `json:"headRefOid"`
	}
	if text := strings.TrimSpace(string(out)); text != "" && json.Unmarshal([]byte(text), &prs) != nil {
		return false
	}
	tips := make([]string, 0, len(prs))
	for _, pr := range prs {
		tips = append(tips, pr.Head)
	}
	merged := carried(ctx, tree, head, tips, timeout)
	if merged && cache != nil {
		cache.set(key, true)
	}
	return merged
}

// Full SHA-1 or SHA-256 object name.
var objectName = lazyRegexp(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// carried reports whether head matches or precedes any commit in tips within tree's repository.
func carried(ctx context.Context, tree, head string, tips []string, timeout time.Duration) bool {
	if slices.Contains(tips, head) {
		return true
	}
	env := plain()
	objectPattern := objectName()
	for _, tip := range tips {
		if !objectPattern.MatchString(tip) {
			continue
		}
		result, err := run(ctx, tree, env, timeout, "merge-base", "--is-ancestor", "--", head, tip)
		if err == nil && result.Code == 0 {
			return true
		}
	}
	return false
}

// headOf returns the commit tree's HEAD is on, or "" when HEAD is unborn or git could not read it.
func headOf(ctx context.Context, tree string, timeout time.Duration) string {
	head, ok, err := output(ctx, tree, timeout, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || !ok || !objectName().MatchString(head) {
		return ""
	}
	return head
}

// End of the line git prints after it deletes a branch: the abbreviated commit the branch pointed at.
var deletedFrom = lazyRegexp(`\(was ([0-9a-f]{4,64})\)\.\s*$`)

// deleteAt deletes branch from repo if it still points at tip after the caller proved tip is reachable without it.
// It returns whether the branch was deleted and, if not, a reason phrased to follow "because". Protected branches, names that cannot
// be passed safely to git (see nameable), and branches pointing elsewhere are skipped, and git refuses branches checked out or under
// rebase or bisect in a worktree. Because git lacks an atomic delete that both checks the expected commit and refuses checked-out
// branches, deleteAt compares the deleted commit printed by git against tip and restores the branch if it moved in between.
func deleteAt(ctx context.Context, repo, branch, tip string, timeout time.Duration) (bool, string) {
	switch {
	case protected()[branch]:
		return false, "it is a protected branch"
	case !nameable(branch):
		return false, "its name is not valid UTF-8"
	case branch == "" || !objectName().MatchString(tip):
		return false, "its expected commit is unknown"
	}
	env := plain()
	// The line git prints on deleting is read below, so git is asked for it untranslated.
	env["LC_ALL"] = "C"
	ref := "refs/heads/" + branch
	at, err := run(ctx, repo, env, timeout, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	switch {
	case err != nil:
		return false, "git could not read it (" + strings.TrimRight(err.Error(), ".") + ")"
	case at.Code != 0:
		return false, "it no longer exists"
	case strings.TrimSpace(at.Stdout) != tip:
		return false, "it moved since it was checked"
	}
	deleted, err := run(ctx, repo, env, timeout, "branch", "-D", "--", branch)
	switch {
	case err != nil:
		return false, "git could not delete it (" + strings.TrimRight(err.Error(), ".") + ")"
	case deleted.Code != 0:
		return false, "git refused to delete it (" + strings.TrimRight(tail(deleted.Stderr), ".") + ")"
	}
	was := deletedFrom().FindStringSubmatch(deleted.Stdout)
	if was == nil || strings.HasPrefix(tip, was[1]) {
		return true, ""
	}
	restored, err := run(ctx, repo, env, timeout, "update-ref", "--no-deref", ref, was[1], "")
	if err != nil || restored.Code != 0 {
		log.Warn().Str("repo", repo).Str("branch", branch).Str("commit", was[1]).
			Msg("A branch moved during deletion and could not be restored. Recreate it with git branch.")
		return false, "it moved during deletion and git could not restore it to " + was[1]
	}
	return false, "it moved since it was checked"
}

// remoteHeads returns origin's branch-to-SHA map from ls-remote, or nil on error.
func remoteHeads(ctx context.Context, repo string, env map[string]string, timeout time.Duration) map[string]string {
	env = git.RepoEnv(ctx, env, repo)
	if env == nil {
		return nil
	}
	result, err := run(ctx, repo, env, timeout, git.LsRemoteArgs("--heads", "--", "origin")...)
	if err != nil || result.Code != 0 {
		return nil
	}
	heads := map[string]string{}
	for line := range strings.Lines(result.Stdout) {
		sha, name, ok := strings.Cut(strings.TrimRight(line, "\r\n"), "\t")
		if branch, isHead := strings.CutPrefix(name, "refs/heads/"); ok && isHead {
			heads[branch] = strings.TrimSpace(sha)
		}
	}
	return heads
}

// Duration for which cached origin heads remain fresh.
const headsFresh = 30 * time.Second

// origins caches recent origin ls-remote results per repository and profile.
type origins struct {
	mu   sync.Mutex
	kept map[string]*origin
}

// origin stores cached branch heads or coordinates an in-flight ls-remote fetch.
type origin struct {
	heads map[string]string
	at    time.Time
	// Closed when the in-flight fetch completes
	reading chan struct{}
}

// get returns cached origin heads within headsFresh, deduplicating concurrent fetches for key.
// Callers must not mutate the returned map.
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

// pushedExact reports whether tree's HEAD matches origin's head for the same branch.
func pushedExact(ctx context.Context, tree string, heads map[string]string, timeout time.Duration) bool {
	branch := currentBranch(ctx, tree, timeout)
	if len(heads) == 0 || branch == "" || heads[branch] == "" {
		return false
	}
	head, ok, err := output(ctx, tree, timeout, "rev-parse", "HEAD")
	return err == nil && ok && head == heads[branch]
}

// repoEnv returns a hardened local git environment with repository filter drivers disabled, or nil if discovery failed.
func repoEnv(ctx context.Context, dir string) map[string]string { return git.RepoEnv(ctx, nil, dir) }
