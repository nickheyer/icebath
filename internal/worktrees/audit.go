package worktrees

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Protected branches that are never deleted.
var protected = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"main": true, "master": true, "develop": true, "dev": true, "trunk": true}
})

// Kanban task worktrees managed and cleaned up by the kanban plugin.
var kanbanTree = lazyRegexp(`^t_[0-9a-f]+$`)

// Branches further ahead of upstream than this are treated as active work rather than merged scratch.
const cherryAhead = 50

// FilterDiscoveryFailed is returned when repository git filter drivers cannot be determined.
const FilterDiscoveryFailed = "The repository's git filters could not be determined."

// Audit verdicts that trigger worktree removal.
var reapVerdicts = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"reap": true, "reap-archive": true, "reap-keep-branch": true}
})

// TreeRecord stores the audit classification and metadata for a worktree under .worktrees.
type TreeRecord struct {
	Name    string  `json:"name"`
	Path    string  `json:"path"`
	Branch  string  `json:"branch"`
	AgeDays float64 `json:"age_days"`
	SizeMB  *int    `json:"size_mb"`
	Verdict string  `json:"verdict"`
	Reason  string  `json:"reason"`
	// Untracked files to archive before removal
	Untracked []string `json:"untracked"`
	// The worktree's HEAD commit when it was audited, the only commit Verdict covers
	head string
}

// BranchRecord stores the cleanup verdict for a local branch.
type BranchRecord struct {
	Name    string `json:"name"`
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	// The branch's commit when it was classified, the only commit Verdict covers
	tip string
}

// ExternalTree describes a git worktree registered outside .worktrees.
type ExternalTree struct {
	Path    string `json:"path"`
	Branch  string `json:"branch"`
	Locked  bool   `json:"locked"`
	Missing bool   `json:"missing"`
}

// gcGit runs git in dir with repository filter hardening, returning exit code 124 on timeout.
func gcGit(ctx context.Context, dir string, timeout time.Duration, args ...string) (*git.Result, error) {
	env := repoEnv(ctx, dir)
	if env == nil {
		return &git.Result{Code: 1, Stderr: FilterDiscoveryFailed}, nil
	}
	result, err := run(ctx, dir, env, timeout, args...)
	if _, ok := errors.AsType[*git.TimeoutError](err); ok {
		return &git.Result{Code: 124, Stderr: "git took longer than " + strs.Span(timeout) + "."}, nil
	}
	return result, err
}

// dirtySplit reports whether tracked files are modified and returns untracked file paths using a lockless status check.
func dirtySplit(ctx context.Context, path string) (bool, []string) {
	env := repoEnv(ctx, path)
	if env == nil {
		return true, nil
	}
	// NUL-terminated entries carry each path exactly, unquoted and with any trailing space, so the archive copies the files that are
	// there. A rename or copy entry is followed by its source path.
	result, err := run(ctx, path, lockless(env), 10*time.Second, "status", "--porcelain", "-z", "--untracked-files=normal")
	if err != nil || result.Code != 0 {
		return true, nil
	}
	var others []string
	entries := 0
	records := strings.Split(result.Stdout, "\x00")
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 {
			continue
		}
		entries++
		code, file := record[:2], record[3:]
		if code == "??" {
			others = append(others, file)
		}
		if strings.ContainsAny(code, "RC") {
			i++
		}
	}
	if len(others) == entries {
		if edits, err := hiddenEdits(ctx, path, nil); err != nil || len(edits) > 0 {
			return true, nil
		}
	}
	return len(others) != entries, others
}

// archiveUntracked copies untracked paths from tree into the profile's prune archive directory.
func archiveUntracked(cfg *config.Config, tree string, paths []string) string {
	dest := filepath.Join(profileDir(cfg), "archive", "worktree-prune", filepath.Base(tree)+"-"+time.Now().Format("20060102-150405"))
	for _, rel := range paths {
		// Non-UTF-8 paths are corrupted to U+FFFD in git output and cannot be opened reliably, so keep the worktree intact.
		if !nameable(rel) {
			log.Warn().Str("path", rel).Msg("Could not archive untracked files from " + tree + " because a filename is not valid UTF-8")
			return ""
		}
		src := filepath.Join(tree, rel)
		info, err := os.Lstat(src)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		target := filepath.Join(dest, rel)
		if err = os.MkdirAll(filepath.Dir(target), 0o777); err == nil {
			if info.IsDir() {
				err = copyTree(src, target)
			} else {
				err = fsx.Copy(src, target)
			}
		}
		if err != nil {
			log.Warn().Err(err).Msg("Could not archive untracked files from " + tree)
			return ""
		}
	}
	if !fsx.Exists(dest) {
		return ""
	}
	return dest
}

// Suffixes added to unpushed-worktree reasons when history is shallow.
const (
	shallowRead   = " (shallow clone, prune will fetch full history before deciding)"
	shallowFailed = " (shallow clone, full history fetch failed)"
)

// history checks whether repo is shallow and deepens it when acting is true, returning a status note if still shallow.
func (w *Worktrees) history(ctx context.Context, cfg *config.Config, repo string, acting bool) string {
	switch {
	case !Shallow(ctx, repo, 5*time.Second):
		return ""
	case !acting:
		return shallowRead
	case deepen(repo, w.remote(context.WithoutCancel(ctx), cfg), 10*time.Minute):
		return ""
	}
	return shallowFailed
}

// originHeads returns origin's branch heads, fetching fresh when acting or using the short-lived cache.
func (w *Worktrees) originHeads(ctx context.Context, cfg *config.Config, repo string, acting bool) map[string]string {
	read := func() map[string]string { return remoteHeads(ctx, repo, w.remote(ctx, cfg), 20*time.Second) }
	if acting {
		return read()
	}
	return w.origins.get(ctx, repo+"\x00"+cfg.Profile(), read)
}

// classifyTree determines the cleanup verdict, reason, and untracked paths for a worktree.
func (w *Worktrees) classifyTree(ctx context.Context, repo, entry string, cache *verdicts, heads func() map[string]string,
	shallow string) (string, string, []string) {
	if kanbanTree().MatchString(filepath.Base(entry)) {
		return "keep", "kanban task worktree managed by kanban cleanup", nil
	}
	if w.lockState(ctx, repo, entry, 5*time.Second) == "live" {
		return "keep", "in use by a running icebath session", nil
	}
	tracked, others := dirtySplit(ctx, entry)
	if tracked {
		return "keep", "uncommitted changes to tracked files", nil
	}
	note := strs.Count(len(others), "untracked file") + " to archive first"
	if unpushed(ctx, entry, 5*time.Second) && !allMerged(ctx, entry, 30*time.Second, cherryAhead, cache) {
		if !pushedExact(ctx, entry, heads(), 10*time.Second) {
			return "keep", "commits not found upstream" + shallow, nil
		}
		if blocked := Blocker(ctx, entry, nil, false); blocked != nil {
			return "keep", blocked.Reason, nil
		}
		if len(others) > 0 {
			return "reap-keep-branch", "pushed to origin for a pull request, branch kept, " + note, others
		}
		return "reap-keep-branch", "pushed to origin for a pull request, branch kept", nil
	}
	if blocked := Blocker(ctx, entry, nil, false); blocked != nil {
		return "keep", blocked.Reason, nil
	}
	if len(others) > 0 {
		return "reap-archive", "merged or pushed, " + note, others
	}
	return "reap", "clean, and fully merged or pushed", nil
}

// External returns the repository's worktrees registered outside .worktrees, flagging missing directories.
func External(ctx context.Context, repo string) ([]ExternalTree, error) {
	result, err := gcGit(ctx, repo, 10*time.Second, "worktree", "list", "--porcelain")
	if err != nil || result.Code != 0 {
		return nil, err
	}
	managed, main := fsx.Resolved(filepath.Join(repo, ".worktrees")), fsx.Resolved(repo)
	var records []ExternalTree
	current := map[string]string{}
	locked := false
	flush := func() {
		path := current["path"]
		if path == "" {
			return
		}
		if resolved := fsx.Resolved(path); resolved == main || fsx.Within(resolved, managed) {
			return
		}
		branch := current["branch"]
		if branch == "" && current["head"] != "" {
			// Represent detached HEAD using git's 7-character short SHA.
			branch = "detached @" + current["head"][:min(7, len(current["head"]))]
		}
		_, err := os.Stat(path)
		records = append(records, ExternalTree{Path: path, Branch: branch, Locked: locked, Missing: err != nil})
	}
	for line := range strings.Lines(result.Stdout) {
		// Only the line end goes, so a worktree folder with a name ending in a space keeps it.
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			flush()
			current, locked = map[string]string{}, false
		case strings.HasPrefix(line, "worktree "):
			current["path"] = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch refs/heads/"):
			current["branch"] = strings.TrimPrefix(line, "branch refs/heads/")
		case strings.HasPrefix(line, "HEAD "):
			current["head"] = strings.TrimPrefix(line, "HEAD ")
		case line == "locked" || strings.HasPrefix(line, "locked "):
			locked = true
		}
	}
	flush()
	return records, nil
}

// PruneMissing prunes git worktree registrations with missing directories on disk.
func PruneMissing(repo string, dryRun bool) ([]string, error) {
	external, err := External(context.Background(), repo)
	if err != nil {
		return nil, err
	}
	var stale []ExternalTree
	for _, tree := range external {
		if tree.Missing && !tree.Locked {
			stale = append(stale, tree)
		}
	}
	if len(stale) == 0 {
		return nil, nil
	}
	var actions []string
	if dryRun {
		for _, tree := range stale {
			actions = append(actions, "Would prune missing worktree "+tree.Path+".")
		}
		return actions, nil
	}
	result, err := gcGit(context.Background(), repo, 15*time.Second, "worktree", "prune")
	if err != nil {
		return nil, err
	}
	if result.Code != 0 {
		return []string{"Failed to prune missing worktrees: " + strings.TrimSpace(result.Stderr)}, nil
	}
	for _, tree := range stale {
		actions = append(actions, "Pruned missing worktree "+tree.Path+".")
	}
	return actions, nil
}

// Audit classifies all worktrees under .worktrees concurrently without modifying them.
// When acting is true, shallow clones are deepened and remote heads are refreshed.
func (w *Worktrees) Audit(ctx context.Context, cfg *config.Config, repo string, sizes bool, olderThanDays *float64,
	acting bool) ([]TreeRecord, error) {
	dir := filepath.Join(repo, ".worktrees")
	if !fsx.Exists(dir) {
		return nil, nil
	}
	shallow := w.history(ctx, cfg, repo, acting)
	cache := loadVerdicts(cfg)
	cache.frozen = shallow != ""
	heads := sync.OnceValue(func() map[string]string { return w.originHeads(ctx, cfg, repo, acting) })
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	found := make([]*TreeRecord, len(entries))
	slots := make(chan struct{}, max(1, min(8, runtime.NumCPU(), len(entries))))
	var wg sync.WaitGroup
	for i, entry := range entries {
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			found[i] = w.audited(ctx, repo, filepath.Join(dir, entry.Name()), sizes, olderThanDays, cache, heads, shallow)
		})
	}
	wg.Wait()
	cache.save()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var records []TreeRecord
	for _, record := range found {
		if record != nil {
			records = append(records, *record)
		}
	}
	return records, nil
}

// audited inspects and classifies a single worktree directory.
func (w *Worktrees) audited(ctx context.Context, repo, path string, sizes bool, olderThanDays *float64, cache *verdicts,
	heads func() map[string]string, shallow string) *TreeRecord {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return nil
	}
	age := time.Since(info.ModTime()).Hours() / 24
	// Read before the tree is classified, so a tree that commits while it is being checked no longer matches when it is reclaimed.
	head := headOf(ctx, path, 5*time.Second)
	branch := ""
	if result, err := gcGit(ctx, path, 5*time.Second, "branch", "--show-current"); err == nil {
		branch = strings.TrimRight(result.Stdout, "\r\n")
	}
	verdict, reason, others := w.classifyTree(ctx, repo, path, cache, heads, shallow)
	if olderThanDays != nil && reapVerdicts()[verdict] && age < *olderThanDays {
		verdict, reason, others = "keep", fmt.Sprintf("eligible for removal, but only %s old (younger than --older-than %s)", strs.Counted(math.Round(age*10)/10, "days"),
			strconv.FormatFloat(*olderThanDays, 'f', -1, 64)), nil
	}
	var mb *int
	if sizes {
		mb = SizeMB(ctx, path, 30*time.Second)
	}
	if others == nil {
		others = []string{}
	}
	return &TreeRecord{Name: filepath.Base(path), Path: path, Branch: branch, AgeDays: age, SizeMB: mb, Verdict: verdict, Reason: reason,
		Untracked: others, head: head}
}

// Reclaim removes worktrees marked for removal, archiving untracked files first.
func (w *Worktrees) Reclaim(cfg *config.Config, repo string, dryRun bool, records []TreeRecord) []string {
	var actions []string
	kept := protected()
	reaping := reapVerdicts()
	for _, record := range records {
		if !reaping[record.Verdict] {
			continue
		}
		if dryRun {
			actions = append(actions, fmt.Sprintf("Would remove %s: %s.", record.Name, record.Reason))
			continue
		}
		// The verdict holds for the commit the tree was audited on: a tree on another commit since then is judged again next time.
		if head := headOf(context.Background(), record.Path, 5*time.Second); head == "" || head != record.head {
			actions = append(actions, fmt.Sprintf("Kept %s, because its commit changed since it was checked.", record.Name))
			continue
		}
		if len(record.Untracked) > 0 {
			archive := archiveUntracked(cfg, record.Path, record.Untracked)
			if archive == "" {
				actions = append(actions, fmt.Sprintf("Kept %s, because its untracked files could not be archived.", record.Name))
				continue
			}
			actions = append(actions, fmt.Sprintf("Archived %s from %s to %s.", strs.Count(len(record.Untracked), "untracked file"), record.Name, archive))
		}
		w.Hooks().Release(record.Path)
		gcGit(context.Background(), repo, 10*time.Second, "worktree", "unlock", record.Path)
		removed, err := gcGit(context.Background(), repo, 30*time.Second, "worktree", "remove", "--force", "--", record.Path)
		switch {
		case err != nil:
			actions = append(actions, fmt.Sprintf("%s could not be removed: %s", record.Name, err))
			continue
		case removed.Code != 0:
			actions = append(actions, fmt.Sprintf("Failed to remove %s: %s", record.Name, strings.TrimSpace(removed.Stderr)))
			continue
		case record.Verdict == "reap-keep-branch":
			actions = append(actions, fmt.Sprintf("Removed %s and kept its branch %s, which is pushed for a pull request.", record.Name, record.Branch))
			continue
		}
		if !nameable(record.Branch) {
			log.Debug().Str("tree", record.Name).Str("branch", record.Branch).Msg("Kept removed worktree branch because its name is not valid UTF-8")
			actions = append(actions, fmt.Sprintf("Removed %s and kept its branch because its name is not valid UTF-8.", record.Name))
			continue
		}
		if record.Branch != "" && !kept[record.Branch] {
			if gone, why := deleteAt(context.Background(), repo, record.Branch, record.head, 10*time.Second); !gone {
				log.Debug().Str("tree", record.Name).Str("branch", record.Branch).Msg("Did not delete removed worktree branch because " + why)
				actions = append(actions, fmt.Sprintf("Removed %s without deleting its branch %s, because %s.", record.Name, record.Branch, why))
				continue
			}
		}
		actions = append(actions, "Removed "+record.Name+".")
	}
	if !dryRun {
		gcGit(context.Background(), repo, 15*time.Second, "worktree", "prune")
	}
	return actions
}

// Branches classifies local branches against upstream merge state, deepening shallow clones when acting is true.
func (w *Worktrees) Branches(ctx context.Context, cfg *config.Config, repo string, acting bool) ([]BranchRecord, error) {
	shallow := w.history(ctx, cfg, repo, acting)
	upstream, err := mergeBase(ctx, repo, 5*time.Second)
	if err != nil || upstream == "" {
		return nil, nil
	}
	// Branches are listed by full ref with the commit each points at, and every check below judges that commit, so the verdict holds
	// for it and ReclaimBranches deletes a branch only while it still points there.
	listed, err := gcGit(ctx, repo, 10*time.Second, "for-each-ref", tipFormat, "refs/heads/")
	if err != nil || listed.Code != 0 {
		return nil, err
	}
	branches := listedTips(listed.Stdout)
	trees, err := gcGit(ctx, repo, 10*time.Second, "worktree", "list", "--porcelain")
	if err != nil || trees.Code != 0 {
		return nil, err
	}
	active := map[string]bool{}
	for _, line := range printed(trees.Stdout) {
		if branch, ok := strings.CutPrefix(line, "branch refs/heads/"); ok {
			active[branch] = true
		}
	}
	mergedOut, err := gcGit(ctx, repo, 15*time.Second, "for-each-ref", "--merged="+upstream, tipFormat, "refs/heads/")
	if err != nil {
		return nil, err
	}
	// The merged branches, each with the commit git found it merged at. A failed listing leaves every branch to the count below.
	merged := map[string]string{}
	if mergedOut.Code == 0 {
		for _, branch := range listedTips(mergedOut.Stdout) {
			merged[branch.name] = branch.tip
		}
	}
	trunk := strings.TrimPrefix(strings.TrimPrefix(upstream, "refs/heads/"), "refs/remotes/")
	classify := func(branch branchTip) (BranchRecord, error) {
		record := BranchRecord{Name: branch.name, Verdict: "keep", tip: branch.tip}
		switch {
		case !nameable(branch.name):
			record.Reason = "could not be checked because its name is not valid UTF-8"
			return record, nil
		case protected()[branch.name] || active[branch.name]:
			record.Reason = "protected or checked out"
			return record, nil
		case merged[branch.name] == branch.tip:
			record.Verdict, record.Reason = "delete", "fully merged into "+trunk
			return record, nil
		}
		ahead, err := gcGit(ctx, repo, 10*time.Second, "rev-list", "--count", upstream+".."+branch.tip, "--")
		if err != nil {
			return BranchRecord{}, err
		}
		// Do not treat a failed or timed-out rev-list count as zero commits.
		if ahead.Code != 0 {
			record.Reason = "could not be checked, because git rev-list failed"
			return record, nil
		}
		count, err := strconv.Atoi(cmp.Or(strings.TrimSpace(ahead.Stdout), "0"))
		if err != nil {
			count = cherryAhead + 1
		}
		switch {
		case count == 0:
			record.Verdict, record.Reason = "delete", "no commits beyond "+trunk
			return record, nil
		case count > cherryAhead:
			record.Reason = strs.Count(count, "commit") + " ahead, on an old base" + shallow
			return record, nil
		}
		cherry, err := gcGit(ctx, repo, 30*time.Second, "cherry", upstream, branch.tip)
		if err != nil {
			return BranchRecord{}, err
		}
		if cherry.Code != 0 {
			record.Reason = "could not be checked, because git cherry failed"
			return record, nil
		}
		lines := git.Lines(cherry.Stdout)
		// git matches a commit without file changes to any other such commit, so each matched commit is also checked for changed files.
		changes := ""
		if matched := cherryMatched(lines); len(matched) > 0 {
			listed, err := gcGit(ctx, repo, 30*time.Second, changeLog(matched)...)
			if err != nil {
				return BranchRecord{}, err
			}
			if listed.Code != 0 {
				record.Reason = "could not be checked, because git log failed"
				return record, nil
			}
			changes = listed.Stdout
		}
		unique := cherryLacking(lines, changes)
		if len(lines) > 0 && unique == 0 {
			record.Verdict, record.Reason = "delete", "every commit has the same change upstream"
			return record, nil
		}
		record.Reason = strs.Count(unique, "commit") + " not upstream" + shallow
		return record, nil
	}
	records := make([]BranchRecord, len(branches))
	errs := make([]error, len(branches))
	slots := make(chan struct{}, max(1, min(8, runtime.NumCPU(), len(branches))))
	var wg sync.WaitGroup
	for i, branch := range branches {
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			records[i], errs[i] = classify(branch)
		})
	}
	wg.Wait()
	if err := errors.Join(append(errs, ctx.Err())...); err != nil {
		return nil, err
	}
	return records, nil
}

// ReclaimBranches deletes local branches marked for deletion (or lists them in dry-run mode). A verdict holds for the commit the
// branch pointed at when Branches classified it, so a branch that has moved since is left alone.
func ReclaimBranches(repo string, dryRun bool, records []BranchRecord) []string {
	var actions []string
	for _, record := range records {
		if record.Verdict != "delete" {
			continue
		}
		if !nameable(record.Name) {
			log.Debug().Str("branch", record.Name).Msg("Kept branch marked for deletion because its name is not valid UTF-8")
			actions = append(actions, fmt.Sprintf("Kept branch %s because its name is not valid UTF-8.", record.Name))
			continue
		}
		if dryRun {
			actions = append(actions, fmt.Sprintf("Would delete branch %s: %s.", record.Name, record.Reason))
			continue
		}
		if gone, why := deleteAt(context.Background(), repo, record.Name, record.tip, 10*time.Second); gone {
			actions = append(actions, "Deleted branch "+record.Name+".")
		} else {
			actions = append(actions, fmt.Sprintf("Did not delete branch %s, because %s.", record.Name, why))
		}
	}
	return actions
}

// SizeMB returns the disk usage of path in megabytes using du or directory traversal, or nil on failure.
func SizeMB(ctx context.Context, path string, timeout time.Duration) *int {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if du, err := exec.LookPath("du"); err == nil {
		out, err := proc.Helper(ctx, nil, du, "-sm", path).Output()
		fields := strings.Fields(string(out))
		if err != nil || len(fields) == 0 {
			return nil
		}
		mb, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil
		}
		return &mb
	}
	var total int64
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	if err != nil {
		return nil
	}
	mb := int((total + 1024*1024 - 1) / (1024 * 1024))
	return &mb
}

// Summary returns the worktree count under .worktrees and total disk usage in MB if below sizeBelow.
func Summary(repo string, sizeBelow int) (int, *int) {
	dir := filepath.Join(repo, ".worktrees")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, nil
	}
	count := 0
	for _, entry := range entries {
		if fsx.IsDir(filepath.Join(dir, entry.Name())) {
			count++
		}
	}
	if sizeBelow > 0 && count >= sizeBelow {
		return count, nil
	}
	return count, SizeMB(context.Background(), dir, 20*time.Second)
}
