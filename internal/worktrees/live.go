package worktrees

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// icebathLock matches git worktree lock reasons created by icebath (pid or session, optional process key and db/at config directory).
var icebathLock = lazyRegexp(`(?s)^icebath (?:pid=(\d+)(?: process=(\S+))?|session=\S+)(?: (db|at)=(.+))?$`)

// processLock formats the git worktree lock reason of a tree this server process holds. A tree held for a session that is still being
// created records db=, so it is judged by its sessions once this process is gone, and any other tree records at=.
func (w *Worktrees) processLock(forSession bool) string {
	reason, kind := fmt.Sprintf("icebath pid=%d", os.Getpid()), "at"
	if forSession {
		kind = "db"
	}
	if key := w.processKey(); key != "" {
		return fmt.Sprintf("%s process=%s %s=%s", reason, key, kind, w.config.Dir())
	}
	if forSession {
		return fmt.Sprintf("%s db=%s", reason, w.config.Dir())
	}
	return reason
}

// processKey returns the key this server process runs under in the settings folder's process registry, or empty if it has none.
func (w *Worktrees) processKey() string {
	if w.sessions != nil {
		if self := w.sessions.Self(); self != nil {
			return self.Key()
		}
	}
	host, _ := os.Hostname()
	for _, process := range running.List(w.config.Dir()) {
		if process.PID == os.Getpid() && process.Host == host {
			return process.Key
		}
	}
	return ""
}

// sessionLock formats a session-scoped git worktree lock reason.
func (w *Worktrees) sessionLock(session string) string {
	return fmt.Sprintf("icebath session=%s db=%s", session, w.config.Dir())
}

// Retain re-locks tree with a session-scoped lock once the creating process exits.
func (w *Worktrees) Retain(repo, tree, session string) bool {
	quiet(repo, nil, 10*time.Second, "worktree unlock before retain failed", "worktree", "unlock", tree)
	result, err := run(context.Background(), repo, nil, 10*time.Second, "worktree", "lock", "--reason", w.sessionLock(session), tree)
	if err != nil {
		log.Debug().Str("tree", tree).Err(err).Msg("worktree retain lock failed")
		return false
	}
	return result.Code == 0
}

// lockReason checks whether tree is a registered worktree and reads its lock reason.
func lockReason(ctx context.Context, repo, tree string, timeout time.Duration) (bool, *string, error) {
	listed, err := run(ctx, repo, nil, timeout, "rev-parse", "--git-common-dir")
	if err != nil {
		return false, nil, err
	}
	// Preserve trailing spaces in directory names by trimming only line terminators.
	common := strings.TrimRight(listed.Stdout, "\r\n")
	if listed.Code != 0 || common == "" {
		return false, nil, errors.New("Directory is not a git repository.")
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
		return false, nil, fmt.Errorf("Cannot parse .git file in %s.", tree)
	}
	// git writes "gitdir: <folder>" and reads the folder up to the line end, so only the space after the colon and the line end go.
	target := strings.TrimRight(strings.TrimPrefix(link, " "), "\r\n")
	if !filepath.IsAbs(target) {
		target = filepath.Join(tree, target)
	}
	admin, err := fsx.Real(target)
	if err != nil {
		return false, nil, err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(repo, common)
	}
	trees, err := fsx.Real(filepath.Join(common, "worktrees"))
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

// lockState returns "live", "dead", or "" describing whether tree's lock is owned by an active subagent pin, process, or resumable session.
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
	m := icebathLock().FindStringSubmatch(*reason)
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

// Maximum wait per session-store read so lock checks never stall worktree cleanup.
const treeReadWait = 2 * time.Second

// stores returns deduplicated session stores across all configured profiles.
// Returns the first error if any profile's session store cannot be opened.
func (w *Worktrees) stores() ([]sessions.Store, error) {
	if w.config == nil {
		store, err := w.sessions.Current()
		if err != nil {
			return nil, err
		}
		return []sessions.Store{store}, nil
	}
	var out []sessions.Store
	names := append([]string{w.config.Profile()}, w.config.Profiles()...)
	for _, name := range names {
		if name == "" {
			continue
		}
		store, err := w.sessions.Of(w.config.In(name))
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, store) {
			out = append(out, store)
		}
	}
	return out, nil
}

// inside returns all deduplicated sessions with a working directory at or under tree across profile stores.
func (w *Worktrees) inside(ctx context.Context, tree string) ([]*sessionsv1.Session, error) {
	stores, err := w.stores()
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
	for _, store := range stores {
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
	}
	return found, nil
}

// listedUnder returns the filter directory for session listing, walking up to an ASCII prefix on Windows for case-insensitive matching.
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

// insideTree reports whether cwd is at or under tree using platform path comparison.
func insideTree(cwd, tree string) bool {
	slashed := func(path string) string { return strings.ReplaceAll(path, `\`, "/") }
	return cwd != "" && fsx.Within(slashed(cwd), slashed(tree))
}

// retained reports whether tree has sessions with pending ledger inputs (or existing messages when pendingOnly is false).
func (w *Worktrees) retained(ctx context.Context, tree string, pendingOnly bool) bool {
	found, err := w.inside(ctx, tree)
	if err != nil {
		log.Debug().Err(err).Msg("retained worktree session check failed, keeping tree")
		return true
	}
	stores, err := w.stores()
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
	// Retain if any session has queued, running, or interrupted ledger input in any store.
	ctx, cancel := context.WithTimeout(ctx, treeReadWait)
	defer cancel()
	statuses := authority.PendingStatuses()
	for _, store := range stores {
		pending, err := store.Ledger().HasPending(ctx, ids, statuses)
		if err != nil || pending {
			return true
		}
	}
	return false
}

// Reasons served gives for a tree that must stay.
const (
	// Another session works in the tree: another process owns it, it is replying, or it lives on a surface no client takes over
	servedSession = "session"
	// The session stores could not be read, so the tree is kept to be safe
	servedUnreadable = "unreadable"
)

// served reports why tree is still active: a subagent pin, a session another process owns, a session replying or living on a surface no
// client takes over, or a plugin's hold. Sessions of the conversation except names are not counted, so a session that is ending does
// not keep its own tree. When another session is the reason, it is returned too.
func (w *Worktrees) served(tree, except string) (string, *sessionsv1.Session) {
	ctx := context.Background()
	if pin := w.pinned(ctx, tree); pin != "" {
		return pin, nil
	}
	found, err := w.inside(ctx, tree)
	if err != nil {
		log.Debug().Err(err).Msg("retained worktree serve check failed, keeping tree")
		return servedUnreadable, nil
	}
	for _, session := range found {
		if except != "" && cmp.Or(session.GetConversationId(), session.GetId()) == except {
			continue
		}
		if owner := session.GetOwner(); owner != nil && !owner.GetHere() {
			return servedSession, session
		}
		if session.GetEnded() != nil {
			continue
		}
		surface := strings.ToLower(cmp.Or(session.GetSurface(), session.GetSource()))
		if session.GetActivity() != "" || surface != "" && !surfaces.IsReclaimable(surface) {
			return servedSession, session
		}
	}
	if holds := w.Hooks().Holds; holds != nil {
		return holds(ctx, tree), nil
	}
	return "", nil
}

// within returns the first matching ancestor root from roots, or empty.
func within(path string, roots []string) string {
	for _, root := range roots {
		if fsx.Within(path, root) {
			return root
		}
	}
	return ""
}

// Live returns PIDs (by path) currently using any directory in paths, excluding exclude PIDs.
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

// StillInUse polls until grace expires and reports whether any non-excluded process still uses tree.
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

// pids formats a comma-separated list of process IDs.
func pids(found []int) string {
	parts := make([]string, 0, len(found))
	for _, pid := range found {
		parts = append(parts, strconv.Itoa(pid))
	}
	return strings.Join(parts, ", ")
}

// lastActivity returns the most recent mtime of HEAD, HEAD reflog, or dirty files in tree.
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
	if dir := strings.TrimRight(gitDir.Stdout, "\r\n"); dir != "" {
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

// inUseSince reports whether a live process is using tree or tree has modifications at or after since.
func inUseSince(tree string, since time.Time, exclude ...int) string {
	if found := Live([]string{tree}, exclude...)[tree]; len(found) > 0 {
		return "in use by process " + pids(found)
	}
	if active := lastActivity(tree); !active.Before(since) {
		return "modified " + strs.Span(max(0, time.Since(active)).Truncate(time.Second)) + " ago"
	}
	return ""
}

// Maximum cache lifetime for subagent pin git discovery.
const pinMemo = 30 * time.Second

// pinCache caches git-discovered worktree pins for running subagent records.
type pinCache struct {
	mu    sync.Mutex
	found map[string]pinFound
}

type pinFound struct {
	at    time.Time
	paths []string
}

// Subagent record fields describing working directories (written by the agent plugin's resumable.go).
const (
	pinCwd       = "cwd"
	pinStartCwd  = "start_cwd"
	pinWorktree  = "worktree"
	pinAtStart   = "worktrees_at_start"
	pinBaselines = "repo_baselines"
	// PinPathsKey stores worktree paths pinned when a stopped subagent record persisted
	PinPathsKey = "pin_paths"
)

// pinned returns the reason a subagent record pins tree (or a subdirectory), "unreadable" when any profile's pins could not be read, or empty if none.
func (w *Worktrees) pinned(ctx context.Context, tree string) string {
	root := fsx.Resolved(tree)
	found, complete := w.pins(ctx)
	for _, p := range found {
		if fsx.Within(p.path, root) {
			return p.reason
		}
	}
	if !complete {
		return "unreadable"
	}
	return ""
}

// treePin pairs a resolved pinned path with its reason.
type treePin struct {
	path, reason string
}

// pins collects all pinned worktrees across configured profiles from their session stores.
// complete is false if any profile's session store or subagent pin list could not be read.
func (w *Worktrees) pins(ctx context.Context) ([]treePin, bool) {
	var out []treePin
	seen := map[string]bool{}
	complete := true
	ctx, cancel := context.WithTimeout(ctx, treeReadWait)
	defer cancel()
	now := time.Now()
	for _, profile := range w.config.Profiles() {
		cfg := w.config.In(profile)
		store, err := w.sessions.Of(cfg)
		if err != nil {
			log.Debug().Str("profile", profile).Err(err).Msg("Failed to open session store for subagent pins")
			complete = false
			continue
		}
		records, err := store.Subagents().PinnedSubagents(ctx, profile, cfg.GetInt(delegationconfig.MaxResumable), now)
		if err != nil {
			log.Debug().Str("profile", profile).Err(err).Msg("Failed to read resumable subagent pins")
			complete = false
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
	return out, complete
}

// LivePins returns worktrees pinned by a running or claimed subagent record, optionally caching git discovery for pinMemo.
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
		// Run git discovery outside the mutex.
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

// PinPaths resolves and deduplicates all worktree paths pinned by a subagent record relative to its baselines.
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

// TreesOf returns resolved worktree paths for the repository containing dir.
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

// Toplevel returns the resolved repository root for dir, or empty if outside a checkout.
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
	top, _, _ := strings.Cut(result.Stdout, "\n")
	top = strings.TrimSuffix(top, "\r")
	if top == "" {
		return ""
	}
	return fsx.Resolved(top)
}

// Texts extracts string elements from a []string or []any slice.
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

// gained returns worktrees present in dir's repository that were not in baseline.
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

// treeOf returns the worktree path stored in a subagent record, or empty.
func treeOf(record *jsonx.Object) string {
	tree, ok := record.Value(pinWorktree).(*jsonx.Object)
	if !ok {
		return ""
	}
	path, _ := tree.Value("path").(string)
	return path
}

// merged resolves, deduplicates, and sorts paths across slices.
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

// KeepSubagent inspects tree and returns a Leftover noting that the worktree and branch remain available to resume.
func (w *Worktrees) KeepSubagent(tree Tree) Leftover {
	l, proven := inspectSubagent(tree)
	if proven {
		l.Note = fmt.Sprintf("Worktree kept at %s with its branch %s, so the subagent can be continued there.", tree.Path, tree.Branch)
	}
	return l
}

// inspectSubagent counts commits and checks dirty state in tree, marking Leftover unproven if git checks fail.
func inspectSubagent(tree Tree) (Leftover, bool) {
	l := Leftover{Path: tree.Path, Branch: tree.Branch}
	if tree.Path == "" || !fsx.IsDir(tree.Path) {
		l.Pruned = true
		return l, false
	}
	if tree.Base == "" {
		return l.unproven("no base commit recorded, cannot count commits", "commits"), false
	}
	ctx := context.Background()
	env := repoEnv(ctx, tree.Path)
	if env == nil {
		return l.unproven("filter discovery failed", "dirty"), false
	}
	// Commits are counted on HEAD and on the tree's own branch, so work committed to the branch counts when the tree has since moved
	// off it. A branch that is gone, renamed or deleted by the subagent, leaves HEAD alone to count.
	counted := []string{"rev-list", "--count", "HEAD"}
	if tree.Branch != "" {
		own, err := run(ctx, tree.Path, env, subagentGit, "rev-parse", "--verify", "--quiet", "refs/heads/"+tree.Branch+"^{commit}")
		if err != nil {
			return l.unproven(fmt.Sprintf("git rev-parse could not run: %v", err), "commits/dirty"), false
		}
		if own.Code == 0 {
			counted = append(counted, "refs/heads/"+tree.Branch)
		}
	}
	var failed, unmeasured []string
	for _, probe := range []struct {
		field, label string
		args         []string
	}{
		{"commits", "rev-list", append(counted, "--not", tree.Base, "--")},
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
				return l.unproven(fmt.Sprintf("unexpected git rev-list output %s", out), "commits/dirty"), false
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
