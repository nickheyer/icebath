package worktrees

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Prefixes for icebath-managed worktrees, which use the base idle threshold. User-named worktrees get 3x.
var autoPrefixes = []string{"icebath-", "subagent-"}

// Tier returns the idle hour threshold before a worktree is eligible for cleanup.
func Tier(name string, hours float64) float64 {
	for _, prefix := range autoPrefixes {
		if strings.HasPrefix(name, prefix) {
			return hours
		}
	}
	return hours * 3
}

// candidate represents a worktree past its idle threshold.
type candidate struct {
	entry string
	mtime time.Time
	force bool
}

var kanbanPrefix = regexp.MustCompile(`^t_[0-9a-f]+`)

// candidates lists .worktrees subdirectories past their idle tier by mtime, excluding kanban trees.
func candidates(dir string, hours float64, now time.Time) []candidate {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []candidate
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() || kanbanPrefix.MatchString(entry.Name()) {
			continue
		}
		tier := time.Duration(Tier(entry.Name(), hours) * float64(time.Hour))
		if info.ModTime().After(now.Add(-tier)) {
			continue
		}
		out = append(out, candidate{path, info.ModTime(), !info.ModTime().After(now.Add(-3 * tier))})
	}
	return out
}

// pruneVerdict pairs a candidate worktree with its cleanup verdict and lock state.
type pruneVerdict struct {
	candidate
	verdict string
	lock    string
}

// classify checks candidate worktrees concurrently for dirty state, unpushed commits, and locks without modifying them.
func (w *Worktrees) classify(cfg *config.Config, repo string, found []candidate) []pruneVerdict {
	ctx := context.Background()
	cache := loadVerdicts(cfg)
	cache.frozen = Shallow(ctx, repo, 5*time.Second)
	remote, github := w.remote(ctx, cfg), w.github(cfg)
	heads := sync.OnceValue(func() map[string]string { return remoteHeads(ctx, repo, remote, 10*time.Second) })
	one := func(c candidate) pruneVerdict {
		if Dirty(c.entry, repo, 5*time.Second) {
			return pruneVerdict{c, "dirty", ""}
		}
		keepBranch := false
		if Unpushed(c.entry, 5*time.Second) {
			merged := allMerged(ctx, c.entry, 30*time.Second, 20, cache) || prMerged(c.entry, github, 15*time.Second, cache)
			if !merged && !pushedExact(ctx, c.entry, heads(), 10*time.Second) {
				return pruneVerdict{c, "unpushed", ""}
			}
			keepBranch = !merged
		}
		lock := w.lockState(ctx, repo, c.entry, 5*time.Second)
		switch {
		case lock == "live":
			return pruneVerdict{c, "locked-live", ""}
		case keepBranch:
			return pruneVerdict{c, "reap-keep-branch", lock}
		}
		return pruneVerdict{c, "reap", lock}
	}
	verdicts := make([]pruneVerdict, len(found))
	slots := make(chan struct{}, max(1, min(8, runtime.NumCPU(), len(found))))
	var wg sync.WaitGroup
	for i, c := range found {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			verdicts[i] = one(c)
		})
	}
	wg.Wait()
	cache.save()
	return verdicts
}

// Human-readable keep reasons for dirty or unpushed verdicts.
var keepReasons = map[string]string{"dirty": "uncommitted changes", "unpushed": "commits that are not pushed"}

// reap removes clean, unlocked worktrees and returns stale unmerged paths and preserved branches.
func (w *Worktrees) reap(repo string, verdicts []pruneVerdict, staleBefore time.Time) ([]string, map[string]bool) {
	var stale []string
	kept := map[string]bool{}
	for _, v := range verdicts {
		name := filepath.Base(v.entry)
		if reason, ok := keepReasons[v.verdict]; ok {
			if !v.mtime.After(staleBefore) {
				stale = append(stale, fmt.Sprintf("%s (%s)", name, reason))
			}
			continue
		}
		if v.verdict == "locked-live" {
			log.Debug().Msg("Skipping live-locked worktree: " + name)
			continue
		}
		if blocked := Blocked(v.entry); blocked != nil {
			stale = append(stale, fmt.Sprintf("%s (%s)", name, blocked.Reason))
			continue
		}
		if v.lock == "dead" {
			quiet(repo, nil, 10*time.Second, "Failed to unlock dead worktree "+name, "worktree", "unlock", v.entry)
		}
		branch, err := w.reapOne(repo, v)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to prune worktree " + name)
		}
		if branch != "" && v.verdict == "reap-keep-branch" {
			kept[branch] = true
		}
	}
	return stale, kept
}

// reapOne removes a single worktree and deletes its branch unless keep-branch is set.
func (w *Worktrees) reapOne(repo string, v pruneVerdict) (string, error) {
	name := filepath.Base(v.entry)
	ctx := context.Background()
	current, err := run(ctx, v.entry, nil, 5*time.Second, "branch", "--show-current")
	if err != nil {
		return "", err
	}
	branch := strings.TrimSpace(current.Stdout)
	w.Hooks().Release(v.entry)
	removed, err := run(ctx, repo, nil, 15*time.Second, "worktree", "remove", "--force", "--", v.entry)
	if err != nil {
		return "", err
	}
	if removed.Code != 0 {
		log.Debug().Str("error", strings.TrimSpace(removed.Stderr)).Msg("Failed to remove worktree " + name)
		return "", nil
	}
	if branch != "" && v.verdict != "reap-keep-branch" {
		if _, err := run(ctx, repo, plain(), 10*time.Second, "branch", "-D", "--", branch); err != nil {
			return branch, err
		}
	}
	log.Debug().Str("tree", name).Bool("force", v.force).Msg("Pruned stale worktree")
	return branch, nil
}

// PruneStale sweeps stale worktrees and orphaned branches, archiving dirty worktrees unless classic mode is enabled.
func (w *Worktrees) PruneStale(ctx context.Context, cfg *config.Config, repo string, hours float64) error {
	defer w.Hooks().Reclaim(ctx)
	dir := filepath.Join(repo, ".worktrees")
	if !fsx.Exists(dir) {
		orphanBranches(repo, nil)
		return nil
	}
	// Deepening runs uncanceled once started, so a stopping caller skips it and everything after it rather than wait minutes.
	if ctx.Err() != nil {
		return nil
	}
	if Shallow(ctx, repo, 5*time.Second) && ctx.Err() == nil {
		deepen(repo, w.remote(context.Background(), cfg), 10*time.Minute)
	}
	if ctx.Err() != nil {
		return nil
	}
	settings := w.Settings(cfg)
	if !settings.Classic() {
		if err := w.Sweep(cfg, repo, hours); err != nil {
			return err
		}
		footprint(repo)
		return nil
	}
	now := time.Now()
	found := candidates(dir, hours, now)
	if len(found) == 0 {
		orphanBranches(repo, nil)
		return nil
	}
	stale, kept := w.reap(repo, w.classify(cfg, repo, found), now.Add(-7*24*time.Hour))
	if len(stale) > 0 {
		sort.Strings(stale)
		log.Warn().Msgf("Kept %s older than a week with unmerged work (manage with /worktree): %s",
			strs.Count(len(stale), "worktree"), strings.Join(stale, ", "))
	}
	orphanBranches(repo, kept)
	footprint(repo)
	return nil
}

// footprint warns when .worktrees reaches 10+ worktrees or 5+ GB.
func footprint(repo string) {
	count, mb := Summary(repo, 10)
	if count >= 10 || mb != nil && *mb >= 5120 {
		size := ""
		if mb != nil && *mb != 0 {
			size = fmt.Sprintf(" (%.1fGB)", float64(*mb)/1024)
		}
		log.Warn().Msgf(".worktrees/ has %s%s. Review and clean them up in /worktree.", strs.Count(count, "tree"), size)
	}
}

// Grace period before unmerged orphan subagent branches become eligible for automatic branch pruning.
const subagentGrace = 24 * time.Hour

// orphanBranches deletes unchecked-out icebath-generated and PR branches.
func orphanBranches(repo string, protect map[string]bool) {
	ctx := context.Background()
	listing, ok, err := output(ctx, repo, 10*time.Second, "branch", "--format=%(refname:short)|%(committerdate:unix)")
	if err != nil || !ok {
		return
	}
	trees, err := run(ctx, repo, nil, 10*time.Second, "worktree", "list", "--porcelain")
	if err != nil {
		return
	}
	active := map[string]bool{"main": true}
	for line := range strings.Lines(trees.Stdout) {
		if branch, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "branch refs/heads/"); ok {
			active[strings.TrimSpace(branch)] = true
		}
	}
	if current, err := run(ctx, repo, nil, 5*time.Second, "branch", "--show-current"); err == nil {
		if branch := strings.TrimSpace(current.Stdout); branch != "" {
			active[branch] = true
		}
	}
	mergedSet := map[string]bool{}
	if mergedOut, ok, err := output(ctx, repo, 10*time.Second, "branch", "--merged", "HEAD", "--format=%(refname:short)"); err == nil && ok {
		for _, b := range strings.Split(mergedOut, "\n") {
			if b = strings.TrimSpace(b); b != "" {
				mergedSet[b] = true
			}
		}
	}
	cutoff := time.Now().Add(-subagentGrace).Unix()
	var orphaned []string
	for _, row := range strings.Split(listing, "\n") {
		branch, stamp, _ := strings.Cut(strings.TrimSpace(row), "|")
		branch = strings.TrimSpace(branch)
		if branch == "" || active[branch] || protect[branch] || !pruned(branch) {
			continue
		}
		if strings.HasPrefix(branch, "icebath-subagent/") && !mergedSet[branch] {
			ts, err := strconv.ParseInt(strings.TrimSpace(stamp), 10, 64)
			if err != nil || ts > cutoff {
				continue
			}
		}
		orphaned = append(orphaned, branch)
	}
	if len(orphaned) == 0 {
		return
	}
	for chunk := range slices.Chunk(orphaned, 50) {
		quiet(repo, plain(), 30*time.Second, "Failed to prune orphaned branches", append([]string{"branch", "-D", "--"}, chunk...)...)
	}
	log.Debug().Int("count", len(orphaned)).Msg("Pruned orphaned branches")
}

// pruned reports whether branch is eligible for automatic branch pruning.
func pruned(branch string) bool {
	return strings.HasPrefix(branch, "icebath/icebath-") || strings.HasPrefix(branch, "icebath/wt-") ||
		strings.HasPrefix(branch, "icebath-wt-") || strings.HasPrefix(branch, "icebath-subagent/") ||
		strings.HasPrefix(branch, "pr-")
}

// Claimed reports whether branch belongs to the icebath or PR namespaces reserved from other features.
func Claimed(branch string) bool {
	return strings.HasPrefix(branch, "icebath/") || strings.HasPrefix(branch, "icebath-subagent/") || pruned(branch)
}

// Decision represents a planned sweep action for a single worktree.
type Decision struct {
	Name     string  `json:"name"`
	Path     string  `json:"path"`
	Action   string  `json:"action"`
	Reason   string  `json:"reason"`
	AgeHours float64 `json:"age_hours"`
	Mtime    float64 `json:"mtime"`
	Force    bool    `json:"force"`
	Verdict  string  `json:"verdict"`
	Lock     string  `json:"lock_state,omitempty"`
	SizeMB   *int    `json:"size_mb"`
	Tier     float64 `json:"tier_hours"`
	Planned  float64 `json:"planned_at"`
	mtime    time.Time
	planned  time.Time
}

// tenths rounds hours to one decimal place.
func tenths(hours float64) float64 { return float64(int(hours*10+0.5)) / 10 }

// survivor determines the action for an idle dirty or unpushed worktree.
func (w *Worktrees) survivor(repo, entry, verdict string, settings Settings, tier time.Duration, now time.Time) (string, string, string, time.Time) {
	what := keepReasons[verdict]
	lock := w.lockState(context.Background(), repo, entry, 5*time.Second)
	if lock == "live" {
		return "skip-live-lock", "lock owner still running", lock, time.Time{}
	}
	active := lastActivity(entry)
	if active.After(now.Add(-tier)) {
		return "skip-young", fmt.Sprintf("%s, last changed %s ago", what, strs.Counted(tenths(now.Sub(active).Hours()), "hours")), lock, active
	}
	if !settings.ArchiveDirty {
		return "keep-" + verdict, what, lock, active
	}
	if unsafe := Preflight(entry, settings.ArchiveMaxFileMB); unsafe != nil {
		return unsafe.Action, unsafe.Reason, lock, active
	}
	return "archive-remove", what, lock, active
}

// budget marks oldest kept worktrees for archive-and-removal until total size fits under maxGB.
func budget(decisions []*Decision, maxGB, maxFileMB float64) {
	var eligible []*Decision
	total := 0
	for _, d := range decisions {
		if d.Action != "keep-dirty" && d.Action != "keep-unpushed" {
			continue
		}
		size := 0
		if mb := SizeMB(context.Background(), d.Path, 2*time.Minute); mb != nil {
			size = *mb
		}
		d.SizeMB = &size
		total += size
		eligible = append(eligible, d)
	}
	slices.SortStableFunc(eligible, func(a, b *Decision) int { return a.mtime.Compare(b.mtime) })
	for _, d := range eligible {
		if float64(total) <= maxGB*1024 {
			break
		}
		if unsafe := Preflight(d.Path, maxFileMB); unsafe != nil {
			d.Action, d.Reason = unsafe.Action, unsafe.Reason
			continue
		}
		d.Action, d.Reason = "archive-remove", fmt.Sprintf("%s, and total worktree usage exceeds the %s disk limit", d.Reason, strs.Counted(maxGB, "GB"))
		total -= *d.SizeMB
	}
}

// Sweep actions that remove or archive a worktree.
var destructive = []string{"remove", "remove-keep-branch", "archive-remove"}

// Plan computes sweep decisions for all worktrees under .worktrees without modifying anything.
func (w *Worktrees) Plan(cfg *config.Config, repo string, hours float64, olderThanDays *float64) []*Decision {
	settings, now := w.Settings(cfg), time.Now()
	dir := filepath.Join(repo, ".worktrees")
	if !fsx.IsDir(dir) {
		return nil
	}
	found := candidates(dir, hours, now)
	doomed := map[string]bool{}
	for _, c := range found {
		doomed[filepath.Base(c.entry)] = true
	}
	var decisions []*Decision
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() || doomed[entry.Name()] {
			continue
		}
		d := &Decision{Name: entry.Name(), Path: path, Action: "skip-young", Reason: "younger than its age limit", AgeHours: tenths(now.Sub(info.ModTime()).Hours())}
		if kanbanTree.MatchString(entry.Name()) {
			d.Action, d.Reason = "skip-kanban", "managed by kanban cleanup"
		}
		decisions = append(decisions, d)
	}
	var verdicts []pruneVerdict
	if len(found) > 0 {
		verdicts = w.classify(cfg, repo, found)
	}
	live := map[string][]int{}
	if !settings.Classic() {
		var paths []string
		for _, v := range verdicts {
			paths = append(paths, v.entry)
		}
		live = Live(paths)
	}
	for _, v := range verdicts {
		name := filepath.Base(v.entry)
		tier := Tier(name, hours)
		d := &Decision{Name: name, Path: v.entry, AgeHours: tenths(now.Sub(v.mtime).Hours()), Mtime: float64(v.mtime.Unix()), Force: v.force,
			Verdict: v.verdict, Lock: v.lock, Tier: tier, Planned: float64(now.Unix()), mtime: v.mtime, planned: now}
		_, archivable := keepReasons[v.verdict]
		switch {
		case len(live[v.entry]) > 0:
			d.Action, d.Reason = "skip-live-process", "in use by process "+pids(live[v.entry])
		case v.verdict == "locked-live":
			d.Action, d.Reason = "skip-live-lock", "lock owner still running"
		case archivable && settings.Classic():
			d.Action, d.Reason = "keep-"+v.verdict, keepReasons[v.verdict]
		case archivable:
			var active time.Time
			d.Action, d.Reason, d.Lock, active = w.survivor(repo, v.entry, v.verdict, settings, time.Duration(tier*float64(time.Hour)), now)
			if !active.IsZero() {
				d.AgeHours = min(d.AgeHours, tenths(now.Sub(active).Hours()))
			}
		default:
			switch blocked := Blocked(v.entry); {
			case blocked != nil:
				d.Action, d.Reason = blocked.Action, blocked.Reason
			case v.verdict == "reap-keep-branch":
				d.Action, d.Reason = "remove-keep-branch", "pushed to origin, branch kept"
			default:
				d.Action, d.Reason = "remove", "clean, and merged or pushed"
			}
		}
		decisions = append(decisions, d)
	}
	if settings.MaxTotalGB != 0 {
		budget(decisions, settings.MaxTotalGB, settings.ArchiveMaxFileMB)
	}
	if olderThanDays != nil {
		for _, d := range decisions {
			if slices.Contains(destructive, d.Action) && d.AgeHours < *olderThanDays*24 {
				d.Action, d.Reason = "skip-young", fmt.Sprintf("idle for %s, younger than --older-than %s", strs.Counted(d.AgeHours, "hours"), strconv.FormatFloat(*olderThanDays, 'g', -1, 64))
			}
		}
	}
	return decisions
}

// published reports whether branch exists on any remote (returns true on uncertainty).
func published(repo, branch string, heads map[string]string, known bool) bool {
	ctx := context.Background()
	remotes, ok, err := output(ctx, repo, 10*time.Second, "remote")
	switch {
	case err != nil:
		return true
	case ok && remotes == "":
		return false
	case !known:
		return true
	}
	if _, in := heads[branch]; in {
		return true
	}
	refs, ok, err := output(ctx, repo, 10*time.Second, "for-each-ref", "--format=%(refname)", "refs/remotes/*/"+branch)
	return err != nil || !ok || refs != ""
}

// indexMoved reports whether tree's staged state changed after archiving.
func indexMoved(tree, captured string) string {
	if state, err := StagedState(tree); err == nil && state == captured {
		return ""
	}
	return "staged changes changed after archiving"
}

// ArchiveRemoval describes the outcome of archiving and removing a worktree.
type ArchiveRemoval struct {
	Ref string
	// Branch preserved after removal, or empty if deleted
	KeptBranch string
	Removed    bool
	// Reason the tree was kept if removal was skipped
	WhyKept string
}

// ArchiveThenRemove snapshots tree to an archive ref and removes it unless modified, in use, or blocked.
func (w *Worktrees) ArchiveThenRemove(cfg *config.Config, repo, tree, reason string, maxMB float64, unlock bool, heads func() (map[string]string, bool), keepBranch bool, exclude ...int) (*ArchiveRemoval, error) {
	started := time.Now()
	archive, err := Snapshot(repo, tree, reason, maxMB)
	if err != nil {
		return nil, err
	}
	blocked := Blocker(context.Background(), tree, archive.Meta.Skipped, true)
	busy := inUseSince(tree, started, exclude...)
	if busy == "" {
		busy = indexMoved(tree, archive.Staged)
	}
	if busy == "" && blocked != nil {
		busy = blocked.Reason
	}
	if busy != "" {
		log.Warn().Str("reason", busy).Msg("Archived " + tree + " to " + archive.Ref + " but keeping it")
		return &ArchiveRemoval{Ref: archive.Ref, WhyKept: busy}, nil
	}
	w.Hooks().Release(tree)
	if unlock {
		quiet(repo, nil, 10*time.Second, "unlock "+tree, "worktree", "unlock", tree)
	}
	removed, err := run(context.Background(), repo, nil, time.Minute, "worktree", "remove", "--force", "--", tree)
	if err != nil {
		return nil, err
	}
	if removed.Code != 0 {
		stderr := strings.TrimSpace(removed.Stderr)
		log.Warn().Str("error", stderr).Msg("Archived " + tree + " to " + archive.Ref + " but could not remove it")
		return &ArchiveRemoval{Ref: archive.Ref, WhyKept: cmp.Or(stderr, "git worktree remove failed")}, nil
	}
	branch := archive.Meta.Branch
	if branch == "" || keepBranch || protected[branch] {
		return &ArchiveRemoval{Ref: archive.Ref, KeptBranch: branch, Removed: true}, nil
	}
	if heads == nil {
		heads = func() (map[string]string, bool) {
			found := remoteHeads(context.Background(), repo, w.remote(context.Background(), cfg), 10*time.Second)
			return found, found != nil
		}
	}
	if found, known := heads(); published(repo, branch, found, known) {
		return &ArchiveRemoval{Ref: archive.Ref, KeptBranch: branch, Removed: true}, nil
	}
	if _, err := run(context.Background(), repo, plain(), 10*time.Second, "branch", "-D", "--", branch); err != nil {
		return nil, err
	}
	return &ArchiveRemoval{Ref: archive.Ref, Removed: true}, nil
}

// recheck validates that a planned worktree is still safe to touch immediately before execution.
func (w *Worktrees) recheck(repo string, d *Decision) (string, string) {
	if !fsx.IsDir(d.Path) {
		return "gone", ""
	}
	lock := w.lockState(context.Background(), repo, d.Path, 5*time.Second)
	if lock == "live" {
		return "lock owner still running", lock
	}
	since := d.planned
	if since.IsZero() {
		since = time.Now()
	}
	if d.Action == "archive-remove" && d.Tier != 0 {
		if earlier := time.Now().Add(-time.Duration(d.Tier * float64(time.Hour))); earlier.Before(since) {
			since = earlier
		}
	}
	if busy := inUseSince(d.Path, since); busy != "" {
		return busy, lock
	}
	if d.Action != "archive-remove" && Dirty(d.Path, repo, 10*time.Second) {
		return "new uncommitted changes", lock
	}
	return "", lock
}

// ArchivedTree records the result of a single archive-and-remove operation.
type ArchivedTree struct {
	Ref     string `json:"ref"`
	Removed bool   `json:"removed"`
	WhyKept string `json:"why_kept,omitempty"`
}

// Execute runs planned sweep actions after re-validating each target worktree.
func (w *Worktrees) Execute(cfg *config.Config, repo string, plan []*Decision) ([]string, map[string]bool, []ArchivedTree) {
	settings := w.Settings(cfg)
	heads := sync.OnceValues(func() (map[string]string, bool) {
		found := remoteHeads(context.Background(), repo, w.remote(context.Background(), cfg), 10*time.Second)
		return found, found != nil
	})
	kept := map[string]bool{}
	var archived []ArchivedTree
	var preserved []string
	for _, d := range plan {
		if strings.HasPrefix(d.Action, "keep-") {
			preserved = append(preserved, fmt.Sprintf("%s (%s)", d.Name, d.Reason))
		}
	}
	for _, d := range plan {
		if !slices.Contains(destructive, d.Action) {
			continue
		}
		why, lock := w.recheck(repo, d)
		if why != "" {
			log.Info().Str("reason", why).Msg("Sweep: keeping " + d.Name)
			continue
		}
		if d.Action != "archive-remove" {
			_, branches := w.reap(repo, []pruneVerdict{{candidate{d.Path, d.mtime, d.Force}, d.Verdict, lock}}, time.Time{})
			for branch := range branches {
				kept[branch] = true
			}
			continue
		}
		removal, err := w.ArchiveThenRemove(cfg, repo, d.Path, "sweep: "+d.Reason, settings.ArchiveMaxFileMB, lock == "dead", heads, false)
		if err != nil {
			log.Warn().Err(err).Msg("Keeping worktree " + d.Name + ": archive failed")
			preserved = append(preserved, d.Name+" (archive failed)")
			continue
		}
		archived = append(archived, ArchivedTree{removal.Ref, removal.Removed, removal.WhyKept})
		if !removal.Removed {
			preserved = append(preserved, fmt.Sprintf("%s (archived to %s, kept: %s)", d.Name, removal.Ref, removal.WhyKept))
		}
		if removal.KeptBranch != "" {
			kept[removal.KeptBranch] = true
		}
	}
	return preserved, kept, archived
}

// Sweep plans, executes, and cleans up stale worktrees, expired archives, and orphaned branches for repo.
func (w *Worktrees) Sweep(cfg *config.Config, repo string, hours float64) error {
	preserved, kept, archived := w.Execute(cfg, repo, w.Plan(cfg, repo, hours, nil))
	removed := 0
	for _, a := range archived {
		if a.Removed {
			removed++
		}
	}
	if removed > 0 {
		log.Warn().Msgf("Archived and removed %s with unmerged work. Restore any in /worktree.", strs.Count(removed, "idle worktree"))
	}
	if len(preserved) > 0 {
		sort.Strings(preserved)
		log.Warn().Msgf("Kept %s (see /worktree for details): %s", strs.Count(len(preserved), "stale worktree"),
			strings.Join(preserved[:min(20, len(preserved))], ", "))
	}
	expired, err := Expire(repo, w.Settings(cfg).ArchiveRetentionDays, false)
	if err != nil {
		return err
	}
	if len(expired) > 0 {
		log.Info().Msgf("Deleted %s older than %s", strs.Count(len(expired), "worktree archive"), w.Settings(cfg).ArchiveRetention)
	}
	orphanBranches(repo, kept)
	return nil
}
