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

	"github.com/nickheyer/icebath/v2/internal/checkpoints"
	"github.com/nickheyer/icebath/v2/internal/config"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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
	plan := Plan{Items: make([]Item, 0, len(record.Entries))}
	for _, entry := range record.Entries {
		plan.Items = append(plan.Items, c.judge(ctx, cfg, entry, now))
	}
	return plan, nil
}

// hold acquires an in-process run lock for profile, returning false if already running.
func (c *Cleanup) hold(profile string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[profile] {
		return false
	}
	c.running[profile] = true
	return true
}

func (c *Cleanup) release(profile string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.running, profile)
}

// ErrRunning indicates a cleanup pass is already active for the profile.
var ErrRunning = errors.New("a cleanup pass for this profile is already in progress")

// Run deletes all entries with Auto disposition, prunes Gone and Drop entries, and updates the profile record.
func (c *Cleanup) Run(ctx context.Context, cfg *config.Config, why string) (Run, error) {
	return c.sweep(ctx, cfg, why, func(item Item) bool { return item.Due == Auto })
}

// Delete deletes a single tracked path on explicit user request unless protected.
func (c *Cleanup) Delete(ctx context.Context, cfg *config.Config, path string) (Run, error) {
	resolved := fsx.Resolved(fsx.ExpandHome(path))
	record, err := c.Load(cfg)
	if err != nil {
		return Run{}, err
	}
	if !slices.ContainsFunc(record.Entries, func(e Entry) bool { return e.Path == resolved }) {
		return Run{}, fmt.Errorf("Path %s is not tracked by disk cleanup. Run /disk-cleanup status to list tracked paths.", path)
	}
	return c.sweep(ctx, cfg, ByPerson, func(item Item) bool {
		return item.Path == resolved && (item.Due == Auto || item.Due == Ask || item.Due == Keep)
	})
}

// sweep executes a cleanup pass over entries matching chosen and updates the profile record.
func (c *Cleanup) sweep(ctx context.Context, cfg *config.Config, why string, chosen func(item Item) bool) (Run, error) {
	profile := cfg.Profile()
	if !c.hold(profile) {
		return Run{}, ErrRunning
	}
	defer c.release(profile)
	plan, err := c.Plan(ctx, cfg)
	if err != nil {
		return Run{}, err
	}
	run := Run{At: time.Now().UTC(), Why: why}
	var doomed []Item
	for _, item := range plan.Items {
		switch {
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
	err = c.change(ctx, cfg, func(record *Record) error {
		gone := map[string]bool{}
		for _, item := range plan.Items {
			if item.Due == Gone || item.Due == Drop {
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
		if why == BySchedule {
			record.Scheduled = run.At
		}
		return nil
	})
	c.Log(cfg, fmt.Sprintf("RUN (%s): %d files, %d dirs, %s", why, run.Deleted, run.Folders, Size(run.Freed)))
	return run, err
}

// delete checkpoints affected projects when enabled, removes matching paths and empty parent directories, and returns deleted paths.
func (c *Cleanup) delete(ctx context.Context, cfg *config.Config, items []Item, run *Run) []string {
	store := checkpoints.Open(cfg)
	snap := cfg.GetBool(diskcleanupconfig.Checkpoints) && store.Enabled()
	taken := map[string]string{}
	if snap {
		for _, item := range items {
			if project, ok := store.Holding(item.Path); ok {
				if _, done := taken[project]; !done {
					taken[project] = store.Take(project, "Before disk cleanup")
				}
			}
		}
	}
	var deleted []string
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		var err error
		if item.Dir {
			err = os.RemoveAll(item.Path)
		} else {
			err = os.Remove(item.Path)
		}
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
	for project, sha := range taken {
		store.RecordSince(project, sha)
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
		if parts, ok := profileParts(cfg, dir); ok && len(parts) > 0 && protectedTop[parts[0]] {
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
	// Cumulative bytes freed, deleted count, last run summary, and next scheduled run (zero if disabled).
	Freed   int64
	Deleted int
	Last    *Run
	Next    time.Time
}

// Status computes current tracked storage statistics for the active profile.
func (c *Cleanup) Status(cfg *config.Config) (Status, error) {
	record, err := c.Load(cfg)
	if err != nil {
		return Status{}, err
	}
	s := Status{Tracked: len(record.Entries), Freed: record.Freed, Deleted: record.Deleted, Last: record.Last, Next: c.next(cfg, record)}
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
