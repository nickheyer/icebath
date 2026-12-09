package worktrees

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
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

// How the tree's lock stands: live while a subagent record pins it, while the process that made it runs or while a resumable session
// works in it, dead once none of them does or for a lock icebath did not make, empty for a tree not locked. A process named by its
// record runs while it holds the record's lock
func (w *Worktrees) lockState(ctx context.Context, repo, tree string, timeout time.Duration) string {
	if w.pinned(ctx, tree) != "" {
		return "live"
	}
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
		listed, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Directory: listedUnder(folder), IncludeArchived: true,
			IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true})
		if err != nil {
			return nil, err
		}
		for _, session := range listed {
			if insideTree(session.GetDirectory(), folder) && !seen[session.GetId()] {
				seen[session.GetId()] = true
				found = append(found, session)
			}
		}
	}
	return found, nil
}

// Folder the listing of the sessions in a tree is narrowed to: the tree, or on Windows, where a path names its folder in any letter case
// and the listing's exact match does not fold case, the nearest folder above it spelled in ASCII alone, whose prefix matches fold every
// case of it. Empty, no narrowing, when there is none
func listedUnder(folder string) string {
	if runtime.GOOS != "windows" {
		return folder
	}
	for dir := filepath.Dir(folder); ; dir = filepath.Dir(dir) {
		if !strings.ContainsFunc(dir, func(r rune) bool { return r >= utf8.RuneSelf }) {
			return dir
		}
		if filepath.Dir(dir) == dir {
			return ""
		}
	}
}

// Whether a session's folder is the tree or lies under it by the system's identity of paths, either separator counted: on Windows in
// any letter case
func insideTree(cwd, tree string) bool {
	slashed := func(path string) string { return strings.ReplaceAll(path, `\`, "/") }
	return cwd != "" && fsx.Within(slashed(cwd), slashed(tree))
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
	if pin := w.pinned(ctx, tree); pin != "" {
		return pin
	}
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

// The longest the git discovery behind the pins of a running subagent record is kept. A record whose working folder moved is discovered
// again at once, as the cache is keyed on every field the discovery reads, so all a kept answer can miss is a tree made within this time,
// which is never past the idle tier of the sweep
const pinMemo = 30 * time.Second

// The git discovery of the pins of running subagent records, kept for pinMemo by the fields of the record it read
type pinCache struct {
	mu    sync.Mutex
	found map[string]pinFound
}

type pinFound struct {
	at    time.Time
	paths []string
}

// The keys of a subagent run record that say where its run works. resumable.go of the agent plugin writes them
const (
	pinCwd       = "cwd"
	pinStartCwd  = "start_cwd"
	pinWorktree  = "worktree"
	pinAtStart   = "worktrees_at_start"
	pinBaselines = "repo_baselines"
	// PinPathsKey holds the trees a stopped record pins, as PinPaths found them when the run stopped
	PinPathsKey = "pin_paths"
)

// Why a subagent record pins the tree: a pin on the tree or on a folder inside it, read fresh from the records of every profile, so a
// continue that claimed a record since a plan was made keeps its tree. Empty when no record pins it
func (w *Worktrees) pinned(ctx context.Context, tree string) string {
	root := fsx.Resolved(tree)
	for _, p := range w.pins(ctx) {
		if fsx.Within(p.path, root) {
			return p.reason
		}
	}
	return ""
}

// One tree a subagent record pins, resolved, and why
type treePin struct {
	path, reason string
}

// Why each tree a live subagent record pins is kept, by the tree resolved, across every profile the settings know: the pinned records of
// each profile the sweep keeps (PinnedSubagents, at most the profile's delegation.max_resumable), a stopped one by the trees it recorded
// as it stopped and a running or claimed one by where it works now as well. A tree is listed once, for the first record that pins it, in
// the order of the profiles and of their records. It only reads the store, and a store it can't read pins nothing
func (w *Worktrees) pins(ctx context.Context) []treePin {
	var out []treePin
	seen := map[string]bool{}
	store, err := w.sessions.Current()
	if err != nil {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, treeReadWait)
	defer cancel()
	now := time.Now()
	for _, profile := range w.config.Profiles() {
		records, err := store.Subagents().PinnedSubagents(ctx, profile, w.config.In(profile).GetInt(delegationconfig.MaxResumable), now)
		if err != nil {
			log.Debug().Str("profile", profile).Err(err).Msg("The pins of resumable subagents could not be read")
			continue
		}
		for _, record := range records {
			paths := Texts(record.Document.Value(PinPathsKey))
			if record.State.Inflight() {
				paths = w.LivePins(ctx, record.Document, true)
			}
			until := "?"
			if !record.Expires.IsZero() {
				until = record.Expires.Local().Format("2006-01-02 15:04")
			}
			for _, path := range paths {
				if key := fsx.Resolved(path); !seen[key] {
					seen[key] = true
					out = append(out, treePin{path: key, reason: fmt.Sprintf("resumable subagent %s (pinned until %s)", record.ID, until)})
				}
			}
		}
	}
	return out
}

// LivePins returns the pins of a running or claimed subagent record: where its run works now (PinPaths) and where the run before it
// stopped, the pin_paths a continued record kept, resolved and sorted. With memo the git discovery is kept for pinMemo by every field of
// the record it reads; the boot recovery and a reclaim store their answer as the pins of the stopped record, so they ask without memo
func (w *Worktrees) LivePins(ctx context.Context, record *jsonx.Object, memo bool) []string {
	kept := Texts(record.Value(PinPathsKey))
	if !memo {
		return merged(kept, PinPaths(ctx, record))
	}
	key, err := jsonx.Encode([]any{record.Value(pinCwd), record.Value(pinStartCwd), record.Value(pinAtStart), record.Value(pinBaselines),
		treeOf(record)})
	if err != nil {
		return merged(kept, PinPaths(ctx, record))
	}
	now := time.Now()
	w.memo.mu.Lock()
	hit, ok := w.memo.found[string(key)]
	w.memo.mu.Unlock()
	if !ok || now.Sub(hit.at) > pinMemo {
		// git runs outside the lock
		hit = pinFound{at: now, paths: PinPaths(ctx, record)}
		w.memo.mu.Lock()
		if w.memo.found == nil {
			w.memo.found = map[string]pinFound{}
		}
		for stale, found := range w.memo.found {
			if now.Sub(found.at) > pinMemo {
				delete(w.memo.found, stale)
			}
		}
		w.memo.found[string(key)] = hit
		w.memo.mu.Unlock()
	}
	return merged(kept, hit.paths)
}

// PinPaths returns the trees a subagent run record pins, resolved and sorted: the tree of its last working folder, its own worktree, and
// every worktree that a repository it worked in gained since it first entered that repository, which it may have added without ever
// working in it, wherever its working folder went afterwards. Each repository is compared with its own baseline: the one it started in
// with worktrees_at_start, every other with its entry of repo_baselines
func PinPaths(ctx context.Context, record *jsonx.Object) []string {
	cwd, _ := record.Value(pinCwd).(string)
	var paths []string
	if top := Toplevel(ctx, cwd); top != "" {
		paths = append(paths, top)
	}
	if tree := treeOf(record); tree != "" {
		paths = append(paths, tree)
	}
	start, _ := record.Value(pinStartCwd).(string)
	paths = append(paths, gained(ctx, cmp.Or(start, cwd), Texts(record.Value(pinAtStart)))...)
	if baselines, ok := record.Value(pinBaselines).(*jsonx.Object); ok {
		for _, main := range baselines.Keys() {
			paths = append(paths, gained(ctx, main, Texts(baselines.Value(main)))...)
		}
	}
	return merged(paths)
}

// TreesOf returns every worktree of the repository the folder is in, as git worktree list names them with the main one first, each
// resolved. None outside a repository, for a folder that is not there, and when git can't tell
func TreesOf(ctx context.Context, dir string) []string {
	if dir == "" || !fsx.IsDir(dir) {
		return nil
	}
	env := repoEnv(ctx, dir)
	if env == nil {
		return nil
	}
	result, err := run(ctx, dir, env, 10*time.Second, "worktree", "list", "--porcelain")
	if err != nil || result.Code != 0 {
		return nil
	}
	var out []string
	for _, line := range strings.Split(result.Stdout, "\n") {
		if path, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "worktree "); ok {
			out = append(out, fsx.Resolved(path))
		}
	}
	return out
}

// Toplevel returns the resolved top folder of the checkout the folder is in, empty outside a checkout and when git can't tell
func Toplevel(ctx context.Context, dir string) string {
	if dir == "" || !fsx.IsDir(dir) {
		return ""
	}
	env := repoEnv(ctx, dir)
	if env == nil {
		return ""
	}
	result, err := run(ctx, dir, env, 10*time.Second, "rev-parse", "--show-toplevel")
	if err != nil || result.Code != 0 {
		return ""
	}
	top, _, _ := strings.Cut(strings.TrimSpace(result.Stdout), "\n")
	if top == "" {
		return ""
	}
	return fsx.Resolved(top)
}

// Texts returns the strings of a list in a record, in order, as the store reads them back or as a writer set them
func Texts(v any) []string {
	switch list := v.(type) {
	case []string:
		return slices.Clone(list)
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

// Worktrees of the repository the folder is in that its baseline did not list. None without a baseline, which no tree is new against
func gained(ctx context.Context, dir string, baseline []string) []string {
	if len(baseline) == 0 {
		return nil
	}
	var out []string
	for _, tree := range TreesOf(ctx, dir) {
		if !slices.Contains(baseline, tree) {
			out = append(out, tree)
		}
	}
	return out
}

// Path of the worktree a subagent run record names, empty for none
func treeOf(record *jsonx.Object) string {
	tree, ok := record.Value(pinWorktree).(*jsonx.Object)
	if !ok {
		return ""
	}
	path, _ := tree.Value("path").(string)
	return path
}

// Every path of the lists, resolved, once each and sorted
func merged(lists ...[]string) []string {
	set := map[string]bool{}
	for _, list := range lists {
		for _, path := range list {
			if path != "" {
				set[fsx.Resolved(path)] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// KeepSubagent reports what a stopped subagent left in its tree, inspected as FinishSubagent inspects it, and keeps the tree and its
// branch whatever they hold, for a subagent that a continue picks up in that tree again. The pin of its record keeps the tree from the
// sweep until the record expires
func (w *Worktrees) KeepSubagent(tree Tree) Leftover {
	l, proven := inspectSubagent(tree)
	if proven {
		l.Note = fmt.Sprintf("Worktree kept at %s with its branch %s, so the subagent can be continued there.", tree.Path, tree.Branch)
	}
	return l
}

// inspectSubagent counts the commits a finished subagent made in its tree and whether the tree holds uncommitted work, and reports
// whether git proved both. A tree that is gone is pruned and proves nothing more, and a count git could not take marks the leftover
// unproven, so nobody reads its zero counts as no work
func inspectSubagent(tree Tree) (Leftover, bool) {
	l := Leftover{Path: tree.Path, Branch: tree.Branch}
	if tree.Path == "" || !fsx.IsDir(tree.Path) {
		l.Pruned = true
		return l, false
	}
	if tree.Base == "" {
		return l.unproven("no base commit recorded, so the commits can't be counted", "commits"), false
	}
	ctx := context.Background()
	env := repoEnv(ctx, tree.Path)
	if env == nil {
		return l.unproven("filter discovery failed", "dirty"), false
	}
	var failed, unmeasured []string
	for _, probe := range []struct {
		field, label string
		args         []string
	}{
		{"commits", "rev-list", []string{"rev-list", "--count", tree.Base + "..HEAD"}},
		{"dirty", "status", []string{"status", "--porcelain", "--untracked-files=normal"}},
	} {
		result, err := run(ctx, tree.Path, env, subagentGit, probe.args...)
		if err != nil {
			return l.unproven(fmt.Sprintf("git %s could not run: %v", probe.label, err), "commits/dirty"), false
		}
		if result.Code != 0 {
			failed = append(failed, fmt.Sprintf("%s exit %d: %s", probe.label, result.Code, strings.TrimSpace(result.Stderr)))
			unmeasured = append(unmeasured, probe.field)
			continue
		}
		out := strings.TrimSpace(result.Stdout)
		if probe.field == "dirty" {
			l.Dirty = out != ""
			continue
		}
		if out != "" {
			n, err := strconv.Atoi(out)
			if err != nil {
				return l.unproven(fmt.Sprintf("git rev-list printed %s instead of a commit count", out), "commits/dirty"), false
			}
			l.Commits = n
		}
	}
	if len(failed) > 0 {
		return l.unproven(strings.Join(failed, ", "), strings.Join(unmeasured, "/")), false
	}
	if !l.Dirty {
		edits, err := hiddenEdits(ctx, tree.Path, nil)
		if err != nil {
			return l.unproven(fmt.Sprintf("index flag probe failed: %v", err), "dirty"), false
		}
		l.Dirty = len(edits) > 0
	}
	return l, true
}
