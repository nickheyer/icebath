package cleanup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	"github.com/lotekrelay/icebath/v2/internal/config"
	diskcleanupconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Cleanup run trigger reasons.
const (
	BySessionEnd = "session_end"
	BySchedule   = "schedule"
	ByPerson     = "person"
)

// Cleanup action dispositions for tracked entries.
const (
	// Delete automatically.
	Auto = "auto"
	// Delete after user confirmation.
	Ask = "ask"
	// Retain until retention threshold is met.
	Keep = "keep"
	// Exclude from deletion and drop from tracking, with Why set.
	Drop = "drop"
	// Already missing on disk, drop from tracking.
	Gone = "gone"
)

// Dues lists the dispositions in the order a listing groups tracked paths by.
var Dues = []string{Auto, Ask, Keep, Drop, Gone}

// Deletable reports whether Delete applies to an item with the disposition due.
func Deletable(due string) bool {
	return due == Auto || due == Ask || due == Keep
}

// Item pairs a tracked Entry with its evaluated cleanup disposition.
type Item struct {
	Entry
	// Full days elapsed since tracking started.
	Days int
	// Planned disposition: Auto, Ask, Keep, Drop, or Gone.
	Due string
	// Reason for Drop disposition, or empty otherwise.
	Why string
}

// Plan stores evaluated dispositions for all tracked entries.
type Plan struct {
	Items []Item
	// When the entries were judged.
	At time.Time
}

// Plan.Of returns all items in the plan matching due.
func (p Plan) Of(due string) []Item {
	var out []Item
	for _, item := range p.Items {
		if item.Due == due {
			out = append(out, item)
		}
	}
	return out
}

// Bytes sums the sizes of items.
func Bytes(items []Item) int64 {
	var total int64
	for _, item := range items {
		total += item.Size
	}
	return total
}

// Older returns the first moment after the plan was judged at which a tracked path is a day older than the plan says, which is when
// its disposition can change, or zero with nothing tracked. A moment already past means the plan is out of date.
func (p Plan) Older() time.Time {
	var next time.Time
	for _, item := range p.Items {
		at := item.At.Add(time.Duration(item.Days+1) * 24 * time.Hour)
		if at.After(p.At) && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	return next
}

// days truncates age to full 24-hour days.
func days(age time.Duration) time.Duration {
	return age.Truncate(24 * time.Hour)
}

// judge evaluates a single tracked entry against current filesystem state and retention rules.
func (c *Cleanup) judge(ctx context.Context, cfg *config.Config, entry Entry, now time.Time) Item {
	age := days(now.Sub(entry.At))
	item := Item{Entry: entry, Days: int(age / (24 * time.Hour)), Due: Keep}
	resolved := fsx.Resolved(entry.Path)
	info, err := os.Lstat(entry.Path)
	switch {
	case err != nil && errors.Is(err, os.ErrNotExist):
		item.Due = Gone
		return item
	case err != nil:
		item.Due, item.Why = Drop, "stat failed: "+err.Error()
		return item
	case info.Mode()&os.ModeSymlink != 0:
		item.Due, item.Why = Drop, "replaced by a symbolic link"
		return item
	case !c.inside(cfg, entry, resolved):
		item.Due, item.Why = Drop, "outside allowed cleanup directories"
		return item
	}
	if why := c.never(ctx, cfg, resolved, entry.Root); why != "" {
		item.Due, item.Why = Drop, why
		return item
	}
	// Re-evaluate inferred test and cron-output categories in case surrounding state changed.
	if entry.Category == Test || entry.Category == CronOutput {
		if again := c.guess(ctx, cfg, resolved, entry.Root); again != entry.Category {
			item.Due, item.Why = Drop, "no longer "+map[string]string{Test: "a test file", CronOutput: "scheduled job output"}[entry.Category]
			return item
		}
	}
	size, modified, _, err := measure(entry.Path)
	if err != nil {
		item.Due, item.Why = Drop, "measurement failed: "+err.Error()
		return item
	}
	if modified.After(entry.Modified.Add(time.Second)) || !entry.Dir && size != entry.Size {
		item.Due, item.Why = Drop, "modified externally since last tracked"
		return item
	}
	item.Size = size
	l := limitsOf(cfg)
	switch {
	case l.auto(entry, age):
		item.Due = Auto
	case l.ask(item.Entry, age):
		item.Due = Ask
	}
	return item
}

// Plan evaluates all tracked entries without modifying files or records.
func (c *Cleanup) Plan(ctx context.Context, cfg *config.Config) (Plan, error) {
	record, err := c.Load(cfg)
	if err != nil {
		return Plan{}, err
	}
	now := time.Now()
	plan := Plan{Items: make([]Item, 0, len(record.Entries)), At: now}
	for _, entry := range record.Entries {
		plan.Items = append(plan.Items, c.judge(ctx, cfg, entry, now))
	}
	return plan, nil
}

// hold registers the single active sweep for profile along with its cancel function, returning ErrRunning, ErrMoving, or ErrClosed
// if a sweep cannot start.
func (c *Cleanup) hold(profile string, cancel context.CancelFunc) (*sweeping, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[profile] != nil {
		return nil, ErrRunning
	}
	if c.root.Err() != nil {
		return nil, ErrClosed
	}
	if moving := c.moving.Load(); moving != nil && (*moving)(profile) {
		return nil, ErrMoving
	}
	active := &sweeping{cancel: cancel, done: make(chan struct{})}
	c.running[profile] = active
	return active, nil
}

// release ends the sweep registered for profile, wakes whoever waits for it and tells the listeners.
func (c *Cleanup) release(profile string, active *sweeping) {
	c.mu.Lock()
	if c.running[profile] == active {
		delete(c.running, profile)
	}
	c.mu.Unlock()
	close(active.done)
	c.told(profile)
}

var (
	// ErrRunning indicates a cleanup pass is already active for the profile.
	ErrRunning = errors.New("A cleanup run for this profile is already in progress. Try again when it ends.")
	// ErrMoving indicates the profile's folder is being moved or deleted, so no cleanup pass starts for it.
	ErrMoving = errors.New("This profile is being moved or deleted. Run disk cleanup again when that has finished.")
	// ErrClosed indicates disk cleanup stopped because icebath is shutting down.
	ErrClosed = errors.New("Disk cleanup stopped because icebath is shutting down.")
	// ErrStopped indicates a cleanup pass stopped early after recording any completed deletions.
	ErrStopped = errors.New("Disk cleanup stopped before finishing. Any files deleted before stopping have been recorded.")
)

// saveWait caps how long a stopped sweep waits to record deletions before exiting.
const saveWait = 10 * time.Second

// Run deletes all entries with Auto disposition, prunes Gone and Drop entries, and updates the profile record.
func (c *Cleanup) Run(ctx context.Context, cfg *config.Config, why string) (Run, error) {
	return c.sweep(ctx, cfg, why, "")
}

// Delete deletes a single tracked path on explicit user request, and leaves every other entry unchanged. A path that is never deleted
// is refused with the reason, and is left tracked until the next run drops it.
func (c *Cleanup) Delete(ctx context.Context, cfg *config.Config, path string) (Run, error) {
	resolved := fsx.Resolved(fsx.ExpandHome(path))
	record, err := c.Load(cfg)
	if err != nil {
		return Run{}, err
	}
	at := slices.IndexFunc(record.Entries, func(e Entry) bool { return e.Path == resolved })
	if at < 0 {
		return Run{}, fmt.Errorf("Path %s is not tracked by disk cleanup. Run /disk-cleanup status to list tracked paths.", path)
	}
	if item := c.judge(ctx, cfg, record.Entries[at], time.Now()); item.Due == Drop {
		return Run{}, fmt.Errorf("%s is never deleted: %s. The next cleanup run stops tracking it, or run /disk-cleanup forget %s now.",
			resolved, item.Why, resolved)
	}
	return c.sweep(ctx, cfg, ByPerson, resolved)
}

// sweep executes a cleanup pass and updates the profile record. With only empty it deletes every entry due Auto and stops tracking
// every entry that is gone or never deleted. With only a tracked path it does so only for that entry, deleting it when Delete applies.
func (c *Cleanup) sweep(ctx context.Context, cfg *config.Config, why, only string) (Run, error) {
	within := func(item Item) bool { return only == "" || item.Path == only }
	chosen := func(item Item) bool {
		if only == "" {
			return item.Due == Auto
		}
		return Deletable(item.Due)
	}
	profile := cfg.Profile()
	// The sweep ends when its caller's context does, when the profile stops (Halt) and when the cleanup closes.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	active, err := c.hold(profile, cancel)
	if err != nil {
		return Run{}, err
	}
	c.told(profile)
	defer c.release(profile, active)
	defer context.AfterFunc(c.root, cancel)()
	plan, err := c.Plan(ctx, cfg)
	if err != nil {
		return Run{}, err
	}
	run := Run{At: time.Now().UTC(), Why: why}
	var doomed []Item
	for _, item := range plan.Items {
		switch {
		case !within(item):
		case item.Due == Gone:
			c.Log(cfg, fmt.Sprintf("STALE: %s (removed from tracking)", item.Path))
		case item.Due == Drop:
			c.Log(cfg, fmt.Sprintf("SKIPPED: %s (%s)", item.Path, item.Why))
			run.Kept = append(run.Kept, item.Path+": "+item.Why+".")
		case chosen(item):
			doomed = append(doomed, item)
		}
	}
	deleted := c.delete(ctx, cfg, doomed, &run)
	// A sweep that was stopped still records what it deleted, while whoever stopped it waits: the files are gone either way, and a
	// record that still lists them would have the next pass report them as deleted by somebody else.
	saving := ctx
	stopped := ctx.Err() != nil
	if stopped {
		var done context.CancelFunc
		saving, done = context.WithTimeout(context.WithoutCancel(ctx), saveWait)
		defer done()
	}
	err = c.change(saving, cfg, func(record *Record) error {
		gone := map[string]bool{}
		for _, item := range plan.Items {
			if within(item) && (item.Due == Gone || item.Due == Drop) {
				gone[item.Path] = true
			}
		}
		for _, path := range deleted {
			gone[path] = true
		}
		record.Entries = slices.DeleteFunc(record.Entries, func(e Entry) bool { return gone[e.Path] })
		record.Freed += run.Freed
		record.Deleted += run.Deleted
		record.Last = &run
		// A scheduled pass that was stopped is not the day's pass: it runs again when the profile is back.
		if why == BySchedule && !stopped {
			record.Scheduled = run.At
		}
		return nil
	})
	if stopped {
		c.Log(cfg, fmt.Sprintf("RUN (%s) stopped early: %d files, %d dirs, %s", why, run.Deleted, run.Folders, Size(run.Freed)))
		return run, cmp.Or(err, ErrStopped)
	}
	c.Log(cfg, fmt.Sprintf("RUN (%s): %d files, %d dirs, %s", why, run.Deleted, run.Folders, Size(run.Freed)))
	// The line for a pass a turn's end started is written here, while the pass is still registered, so whoever waits for the pass
	// to end (Halt before a profile's folder changes, Close on shutdown) waits for the line too.
	if err == nil && why == BySessionEnd && (run.Deleted > 0 || run.Folders > 0) {
		c.Log(cfg, "AUTO_QUICK (session_end): deleted="+strs.Number(float64(run.Deleted))+" dirs="+strs.Number(float64(run.Folders))+
			" freed="+Size(run.Freed))
	}
	return run, err
}

// removePath deletes a single tracked file or directory during a sweep.
var removePath = defaultRemove

func defaultRemove(_ context.Context, path string, dir bool) error {
	if dir {
		return os.RemoveAll(path)
	}
	return os.Remove(path)
}

// delete checkpoints affected projects when enabled, removes matching paths and empty parent directories, and returns deleted paths.
func (c *Cleanup) delete(ctx context.Context, cfg *config.Config, items []Item, run *Run) []string {
	store := checkpoints.Open(cfg)
	snap := cfg.GetBool(diskcleanupconfig.Checkpoints) && store.Enabled()
	// Each project a path lies in is snapshotted, so /rollback can bring the files back, and then marked, so what the cleanup deletes
	// there is recorded as the agent's change. The mark is the baseline, since pruning can drop a snapshot while the cleanup runs.
	marked := map[string]checkpoints.Baseline{}
	if snap {
		for _, item := range items {
			if project, ok := store.Holding(item.Path); ok {
				if _, done := marked[project]; !done {
					store.Take(ctx, project, "Before disk cleanup")
					marked[project] = store.Mark(ctx, project)
				}
			}
		}
	}
	var deleted []string
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		err := removePath(ctx, item.Path, item.Dir)
		if err != nil {
			c.Log(cfg, fmt.Sprintf("ERROR deleting %s: %s", item.Path, err))
			run.Errors = append(run.Errors, item.Path+": "+err.Error())
			continue
		}
		c.Log(cfg, fmt.Sprintf("DELETED: %s (%s, %s)", item.Path, item.Category, Size(item.Size)))
		deleted = append(deleted, item.Path)
		run.Deleted++
		run.Freed += item.Size
		run.Folders += c.emptied(ctx, cfg, filepath.Dir(item.Path), item.Root)
	}
	for project, baseline := range marked {
		store.RecordSince(project, baseline)
	}
	return deleted
}

// emptied removes empty parent directories up to root, stopping before protected directories, and returns the count removed.
func (c *Cleanup) emptied(ctx context.Context, cfg *config.Config, dir, root string) int {
	removed := 0
	for ; dir != root && fsx.Within(dir, root) && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if c.never(ctx, cfg, dir, root) != "" {
			break
		}
		if parts, ok := profileParts(cfg, dir); ok && len(parts) > 0 && protectedTop()[parts[0]] {
			break
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) > 0 || os.Remove(dir) != nil {
			break
		}
		c.Log(cfg, fmt.Sprintf("DELETED: %s (empty dir)", dir))
		removed++
	}
	return removed
}

// Total aggregates tracked entry count and byte size for one category.
type Total struct {
	Category string
	Count    int
	Size     int64
}

// Status summarizes tracked storage usage and run history for a profile.
type Status struct {
	// Categories sorted by descending size.
	Categories []Total
	// Up to 10 largest existing tracked paths.
	Largest []Entry
	Tracked int
	Size    int64
	// Cumulative bytes freed, deleted count and last run summary.
	Freed   int64
	Deleted int
	Last    *Run
	// Next scheduled pass, zero when scheduling is off or when a scheduled pass is due now.
	Next time.Time
	// DueNow is true when a scheduled pass is due: the runner starts it at its next look, within a minute, unless the profile is paused.
	DueNow bool
}

// Status computes current tracked storage statistics for the active profile.
func (c *Cleanup) Status(cfg *config.Config) (Status, error) {
	record, err := c.Load(cfg)
	if err != nil {
		return Status{}, err
	}
	s := Status{Tracked: len(record.Entries), Freed: record.Freed, Deleted: record.Deleted, Last: record.Last, Next: c.next(cfg, record)}
	if !s.Next.IsZero() && !time.Now().Before(s.Next) {
		s.Next, s.DueNow = time.Time{}, true
	}
	for _, entry := range record.Entries {
		s.Size += entry.Size
		at := slices.IndexFunc(s.Categories, func(t Total) bool { return t.Category == entry.Category })
		if at < 0 {
			s.Categories = append(s.Categories, Total{Category: entry.Category})
			at = len(s.Categories) - 1
		}
		s.Categories[at].Count++
		s.Categories[at].Size += entry.Size
		if fsx.Lexists(entry.Path) {
			s.Largest = append(s.Largest, entry)
		}
	}
	slices.SortStableFunc(s.Categories, func(a, b Total) int { return cmp.Compare(b.Size, a.Size) })
	slices.SortStableFunc(s.Largest, func(a, b Entry) int { return cmp.Compare(b.Size, a.Size) })
	s.Largest = s.Largest[:min(len(s.Largest), 10)]
	return s, nil
}

// next returns the next scheduled cleanup time, or zero if scheduled cleanup is disabled.
func (c *Cleanup) next(cfg *config.Config, record Record) time.Time {
	every := cfg.GetDuration(diskcleanupconfig.Every)
	if !cfg.GetBool(diskcleanupconfig.Enabled) || every <= 0 {
		return time.Time{}
	}
	if record.Scheduled.IsZero() {
		return time.Now()
	}
	return record.Scheduled.Add(every)
}

// Due reports whether a scheduled cleanup pass is due for the active profile.
func (c *Cleanup) Due(cfg *config.Config) bool {
	record, err := c.Load(cfg)
	if err != nil {
		return false
	}
	next := c.next(cfg, record)
	return !next.IsZero() && !time.Now().Before(next)
}
