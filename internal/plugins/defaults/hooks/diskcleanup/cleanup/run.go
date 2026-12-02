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

// Why a run was made, as the record and the audit log say it
const (
	BySessionEnd = "session_end"
	BySchedule   = "schedule"
	ByPerson     = "person"
)

// What a run does with a tracked path
const (
	// Deleted without asking
	Auto = "auto"
	// Deleted once a person says so
	Ask = "ask"
	// Left tracked until it is due
	Keep = "keep"
	// Never deleted, and dropped from the record, Why saying why
	Drop = "drop"
	// Gone already, and dropped from the record
	Gone = "gone"
)

// One tracked path as a run sees it
type Item struct {
	Entry
	// Whole days since it was tracked
	Days int
	// What a run does with it, one of Auto, Ask, Keep, Drop and Gone
	Due string
	// Why it is dropped, a phrase, empty for one that is not
	Why string
}

// What a run would do now, nothing changed: each tracked path by what becomes of it
type Plan struct {
	Items []Item
}

// The items of the plan a run does the thing to
func (p Plan) Of(due string) []Item {
	var out []Item
	for _, item := range p.Items {
		if item.Due == due {
			out = append(out, item)
		}
	}
	return out
}

// Bytes the items hold
func Bytes(items []Item) int64 {
	var total int64
	for _, item := range items {
		total += item.Size
	}
	return total
}

// Whole days the duration holds, as alpha counts the age of what it tracks
func days(age time.Duration) time.Duration {
	return age.Truncate(24 * time.Hour)
}

// What becomes of one tracked path now: gone, dropped with why, due without asking or once asked, or kept for later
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
		item.Due, item.Why = Drop, "it can't be looked at: "+err.Error()
		return item
	case info.Mode()&os.ModeSymlink != 0:
		item.Due, item.Why = Drop, "a link stands in its place now"
		return item
	case !c.inside(cfg, entry, resolved):
		item.Due, item.Why = Drop, "it lies outside the folders disk cleanup may clean in"
		return item
	}
	if why := c.never(ctx, cfg, resolved, entry.Root); why != "" {
		item.Due, item.Why = Drop, why
		return item
	}
	// What was guessed to be test output or job output is guessed again, as alpha does, since what lies around it may have changed
	if entry.Category == Test || entry.Category == CronOutput {
		if again := c.guess(ctx, cfg, resolved, entry.Root); again != entry.Category {
			item.Due, item.Why = Drop, "it is no longer "+map[string]string{Test: "a test file", CronOutput: "output of a job"}[entry.Category]
			return item
		}
	}
	size, modified, _, err := measure(entry.Path)
	if err != nil {
		item.Due, item.Why = Drop, "it can't be measured: "+err.Error()
		return item
	}
	if modified.After(entry.Modified.Add(time.Second)) || !entry.Dir && size != entry.Size {
		item.Due, item.Why = Drop, "it changed since icebath last left it"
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

// What a run would do now, changing nothing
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

// Runs held for one profile at a time, false when one goes on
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

// Error of a run asked for while one goes on
var ErrRunning = errors.New("A cleanup of this profile is going on already. Wait for it to end.")

// Deletes what is due without asking: test files, temporary files and output of jobs old enough; drops from the record what is gone and
// what may never go, saying why in the audit log; keeps the rest. What it did is kept as the last run of the record
func (c *Cleanup) Run(ctx context.Context, cfg *config.Config, why string) (Run, error) {
	return c.sweep(ctx, cfg, why, func(item Item) bool { return item.Due == Auto })
}

// Deletes one tracked path whatever its kind, a person having said so, unless it may never go: what came of it
func (c *Cleanup) Delete(ctx context.Context, cfg *config.Config, path string) (Run, error) {
	resolved := fsx.Resolved(fsx.ExpandHome(path))
	record, err := c.Load(cfg)
	if err != nil {
		return Run{}, err
	}
	if !slices.ContainsFunc(record.Entries, func(e Entry) bool { return e.Path == resolved }) {
		return Run{}, fmt.Errorf("Disk cleanup does not track %s. /disk-cleanup status lists what it tracks.", path)
	}
	return c.sweep(ctx, cfg, ByPerson, func(item Item) bool {
		return item.Path == resolved && (item.Due == Auto || item.Due == Ask || item.Due == Keep)
	})
}

// One pass over the record: what chosen picks deleted, a checkpoint of each project holding some of it taken first, the folders it emptied
// up to where it was tracked removed; what is gone or dropped leaves the record, the rest stays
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

// Deletes the items, a snapshot of each checkpoints project holding some taken first when the settings ask for it so /rollback brings them
// back, and the folders each leaves empty removed up to the folder it was tracked under: the paths deleted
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

// Removes the folder and those above it that the deletion left empty, up to the folder the path was tracked under and never a folder a
// feature keeps or icebath's own: how many went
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

// One kind of what is tracked: how many and their bytes
type Total struct {
	Category string
	Count    int
	Size     int64
}

// What is tracked for a profile, as status shows it
type Status struct {
	// Each kind, the largest first
	Categories []Total
	// The ten largest tracked paths still there
	Largest []Entry
	Tracked int
	Size    int64
	// What the cleanup freed since the record began, its last run, and when the schedule runs next, zero for never
	Freed   int64
	Deleted int
	Last    *Run
	Next    time.Time
}

// What is tracked for the profile, and what the cleanup did so far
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

// When the schedule cleans the profile next, zero when it is off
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

// Whether the schedule is due to clean the profile now
func (c *Cleanup) Due(cfg *config.Config) bool {
	record, err := c.Load(cfg)
	if err != nil {
		return false
	}
	next := c.next(cfg, record)
	return !next.IsZero() && !time.Now().Before(next)
}
