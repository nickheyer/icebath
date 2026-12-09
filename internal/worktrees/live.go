package worktrees

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// icebathLock matches the lock reason on a tree that icebath created: the process using the tree, with the process name from its record
// when the record has a name, or the session working in it. A db= folder is the icebath whose sessions show whether the tree is still in
// use. An at= folder only has the process record
var icebathLock = regexp.MustCompile(`(?s)^icebath (?:pid=(\d+)(?: process=(\S+))?|session=\S+)(?: (db|at)=(.+))?$`)

// Lock reason of a tree the process of the pid uses. A launch's tree names the folder whose sessions keep it after the process ends
func (w *Worktrees) pidLock(pid int, launch bool) string {
	reason, kind := fmt.Sprintf("icebath pid=%d", pid), "at"
	if launch {
		kind = "db"
	}
	if key := w.processOf(pid); key != "" {
		return fmt.Sprintf("%s process=%s %s=%s", reason, key, kind, w.config.Dir())
	}
	if launch {
		return fmt.Sprintf("%s db=%s", reason, w.config.Dir())
	}
	return reason
}

// Key of the record of the icebath process of the pid on this computer, among the processes of the settings folder. Empty for none
func (w *Worktrees) processOf(pid int) string {
	if self := w.sessions.Self(); self != nil && pid == os.Getpid() {
		return self.Key()
	}
	host, _ := os.Hostname()
	for _, process := range running.List(w.config.Dir()) {
		if process.PID == pid && process.Host == host {
			return process.Key
		}
	}
	return ""
}

// Lock reason of a tree kept for the session working in it
func (w *Worktrees) sessionLock(session string) string {
	return fmt.Sprintf("icebath session=%s db=%s", session, w.config.Dir())
}

// Locks the tree again for the session working in it, once the process that made it ends
func (w *Worktrees) Retain(repo, tree, session string) bool {
	quiet(repo, nil, 10*time.Second, "worktree unlock before retain failed", "worktree", "unlock", tree)
	result, err := run(context.Background(), repo, nil, 10*time.Second, "worktree", "lock", "--reason", w.sessionLock(session), tree)
	if err != nil {
		log.Debug().Str("tree", tree).Err(err).Msg("worktree retain lock failed")
		return false
	}
	return result.Code == 0
}

// Whether the tree is one of the repository's worktrees, and its lock reason, nil when it is not locked, read from its admin folder
func lockReason(ctx context.Context, repo, tree string, timeout time.Duration) (bool, *string, error) {
	common, ok, err := output(ctx, repo, timeout, "rev-parse", "--git-common-dir")
	if err != nil {
		return false, nil, err
	}
	if !ok || common == "" {
		return false, nil, errors.New("The folder is not a git repository.")
	}
	dotGit := filepath.Join(tree, ".git")
	if !fsx.IsFile(dotGit) {
		return false, nil, nil
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return false, nil, err
	}
	link, ok := strings.CutPrefix(strings.TrimPrefix(string(data), bom), "gitdir:")
	if !ok {
		return false, nil, fmt.Errorf("The .git file in %s cannot be read.", tree)
	}
	target := strings.TrimSpace(link)
	if !filepath.IsAbs(target) {
		target = filepath.Join(tree, target)
	}
	admin, err := filepath.EvalSymlinks(target)
	if err != nil {
		return false, nil, err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(repo, common)
	}
	trees, err := filepath.EvalSymlinks(filepath.Join(common, "worktrees"))
	if err != nil {
		return false, nil, err
	}
	if filepath.Dir(admin) != trees {
		return false, nil, nil
	}
	locked, err := os.ReadFile(filepath.Join(admin, "locked"))
	if os.IsNotExist(err) {
		return true, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	reason := strings.Trim(strings.TrimPrefix(strings.ToValidUTF8(string(locked), "�"), bom), " \t\n\v\f\r")
	return true, &reason, nil
}

// How the tree's lock stands: live while the process that made it runs or a resumable session works in it, dead once neither does or
// for a lock icebath did not make, empty for a tree not locked. A process named by its record runs while it holds the record's lock
func (w *Worktrees) lockState(ctx context.Context, repo, tree string, timeout time.Duration) string {
	found, reason, err := lockReason(ctx, repo, tree, timeout)
	switch {
	case err != nil:
		return "live"
	case !found || reason == nil:
		return ""
	case !strings.HasPrefix(*reason, "icebath "):
		return "dead"
	}
	m := icebathLock.FindStringSubmatch(*reason)
	if m == nil {
		return "live"
	}
	pid, key, kind, folder := m[1], m[2], m[3], m[4]
	switch {
	case key != "":
		if running.Live(folder, key) {
			return "live"
		}
	case pid != "":
		n, err := strconv.Atoi(pid)
		if err != nil || n == os.Getpid() || n > 1<<31-1 || terminal.Running(n) {
			return "live"
		}
	}
	if kind == "db" {
		if folder != w.config.Dir() || w.retained(ctx, tree, false) {
			return "live"
		}
		return "dead"
	}
	if pid != "" {
		return "dead"
	}
	return "live"
}

// The longest a check of a tree waits on the session store for each of its reads. A read the store can't answer in that time counts as the
// store being unreadable, which keeps the tree, so a busy store never holds up the upkeep of trees
const treeReadWait = 2 * time.Second

// Sessions of the store whose folder is the tree or lies under it, by the tree as given and as its links resolve, each once in the order
// first listed. None read for its preview, which none of the callers looks at. The reads give up after treeReadWait
func (w *Worktrees) inside(ctx context.Context, tree string) ([]*sessionsv1.Session, error) {
	store, err := w.sessions.Current()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, treeReadWait)
	defer cancel()
	folders := []string{filepath.Clean(tree)}
	if resolved := fsx.Resolved(tree); resolved != folders[0] {
		folders = append(folders, resolved)
	}
	var found []*sessionsv1.Session
	seen := map[string]bool{}
	for _, folder := range folders {
		listed, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Directory: folder, IncludeArchived: true, IncludeHidden: true,
			IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true})
		if err != nil {
			return nil, err
		}
		for _, session := range listed {
			if !seen[session.GetId()] {
				seen[session.GetId()] = true
				found = append(found, session)
			}
		}
	}
	return found, nil
}

// Whether a session that can be resumed works in the tree: one with messages, or with messages waiting for their turn; pendingOnly
// counts the waiting messages alone. True when the store can't tell
func (w *Worktrees) retained(ctx context.Context, tree string, pendingOnly bool) bool {
	found, err := w.inside(ctx, tree)
	if err != nil {
		log.Debug().Err(err).Msg("retained worktree session check failed, keeping tree")
		return true
	}
	store, err := w.sessions.Current()
	if err != nil {
		return true
	}
	ids := make([]string, 0, len(found))
	for _, session := range found {
		if !pendingOnly && session.GetMessages() > 0 {
			return true
		}
		ids = append(ids, session.GetId())
	}
	if len(ids) == 0 {
		return false
	}
	// An input queued, running or cut short in one of the sessions keeps the tree, in one read of the ledger for every session, which gives
	// up after treeReadWait
	ctx, cancel := context.WithTimeout(ctx, treeReadWait)
	defer cancel()
	pending, err := store.Ledger().HasPending(ctx, ids, authority.PendingStatuses())
	return err != nil || pending
}

// Why the tree is still worked in: a session there that another process runs, one in the middle of a turn, one a messaging chat, a
// schedule or an agent keeps going, the store unreadable, or what a feature that works in trees says. Empty when nothing serves it. A
// session of the app or the command line this process leaves idle as it ends is no reason
func (w *Worktrees) served(tree string) string {
	ctx := context.Background()
	found, err := w.inside(ctx, tree)
	if err != nil {
		log.Debug().Err(err).Msg("retained worktree serve check failed, keeping tree")
		return "unreadable"
	}
	for _, session := range found {
		if owner := session.GetOwner(); owner != nil && !owner.GetHere() {
			return "session"
		}
		if session.GetEnded() != nil {
			continue
		}
		surface := strings.ToLower(cmp.Or(session.GetSurface(), session.GetSource()))
		if session.GetActivity() != "" || surface != "" && surface != "tui" && surface != "cli" {
			return "session"
		}
	}
	if holds := w.Hooks().Holds; holds != nil {
		return holds(ctx, tree)
	}
	return ""
}

// Root among the roots the path is or lies under, empty for none
func within(path string, roots []string) string {
	for _, root := range roots {
		if fsx.Within(path, root) {
			return root
		}
	}
	return ""
}

// Processes working in each of the paths, by the path as given: their folder, or on Linux a file they hold open, lies in it. The
// excluded processes are left out
func Live(paths []string, exclude ...int) map[string][]int {
	roots := map[string]string{}
	for _, path := range paths {
		roots[fsx.Resolved(path)] = path
	}
	out := map[string][]int{}
	if len(roots) == 0 {
		return out
	}
	ordered := make([]string, 0, len(roots))
	for root := range roots {
		ordered = append(ordered, root)
	}
	slices.SortFunc(ordered, func(a, b string) int { return len(b) - len(a) })
	scan(func(pid int, place string) bool {
		if slices.Contains(exclude, pid) {
			return true
		}
		root := within(place, ordered)
		if root != "" {
			out[roots[root]] = append(out[roots[root]], pid)
		}
		return root != ""
	})
	for path := range out {
		slices.Sort(out[path])
	}
	return out
}

// Whether a process other than this one still works in the tree once the grace passed
func StillInUse(tree string, grace time.Duration, exclude ...int) bool {
	deadline := time.Now().Add(grace)
	for len(Live([]string{tree}, append(exclude, os.Getpid())...)[tree]) > 0 {
		if !time.Now().Before(deadline) {
			return true
		}
		time.Sleep(250 * time.Millisecond)
	}
	return false
}

// pids returns every process id in the list, for a reason.
func pids(found []int) string {
	parts := make([]string, 0, len(found))
	for _, pid := range found {
		parts = append(parts, strconv.Itoa(pid))
	}
	return strings.Join(parts, ", ")
}

// Latest time anything happened in the tree: its HEAD and that log moved, a changed or new file was written, or the folder of a deleted
// one changed. Now when git can't tell
func lastActivity(tree string) time.Time {
	ctx := context.Background()
	env := repoEnv(ctx, tree)
	if env == nil {
		return time.Now()
	}
	env["GIT_OPTIONAL_LOCKS"] = "0"
	gitDir, err := run(ctx, tree, env, 10*time.Second, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return time.Now()
	}
	status, err := run(ctx, tree, env, time.Minute, "status", "--porcelain", "-z", "-uall", "--no-renames")
	if err != nil || status.Code != 0 {
		return time.Now()
	}
	var candidates []string
	if dir := strings.TrimSpace(gitDir.Stdout); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "HEAD"), filepath.Join(dir, "logs", "HEAD"))
	}
	var changed []string
	for _, entry := range strings.Split(status.Stdout, "\x00") {
		if len(entry) > 3 {
			changed = append(changed, filepath.Join(tree, entry[3:]))
		}
	}
	candidates = append(candidates, changed...)
	root := filepath.Clean(tree)
	for _, item := range changed {
		parent := filepath.Dir(item)
		for fsx.Below(parent, root) {
			if fsx.Lexists(parent) {
				break
			}
			parent = filepath.Dir(parent)
		}
		candidates = append(candidates, parent)
	}
	var newest time.Time
	seen := map[string]bool{}
	for _, candidate := range candidates {
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		if info, err := os.Lstat(candidate); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return newest
}

// Why the tree must not be removed now: a process working in it, or a change at or after the time. Empty while it sits idle
func inUseSince(tree string, since time.Time, exclude ...int) string {
	if found := Live([]string{tree}, exclude...)[tree]; len(found) > 0 {
		return "it is in use by process " + pids(found)
	}
	if active := lastActivity(tree); !active.Before(since) {
		return "it changed " + strs.Span(max(0, time.Since(active)).Truncate(time.Second)) + " ago"
	}
	return ""
}
