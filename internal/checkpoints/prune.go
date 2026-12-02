package checkpoints

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	checkpointsconfig "github.com/nickheyer/icebath/v2/internal/checkpoints/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Git step of a rewrite of the store's histories that must succeed, its failure stopping the prune
func (s *Store) must(st step, args ...string) (string, error) {
	ok, out, errs := s.git(s.base, st, args...)
	if !ok {
		return "", fmt.Errorf("`git %s` failed for the checkpoints: %s", args[0], errs)
	}
	return out, nil
}

// Expires every reflog and collects the store's garbage, then puts back the folders a bare repository keeps and clears the mark of a
// collection left for later
func (s *Store) reclaim() error {
	if _, err := s.must(step{}, "reflog", "expire", "--expire=now", "--all"); err != nil {
		return err
	}
	if _, err := s.must(step{timeout: s.timeout * 3}, "gc", "--prune=now", "--quiet"); err != nil {
		return err
	}
	for _, dir := range []string{filepath.Join("refs", "heads"), "branches"} {
		if err := os.MkdirAll(filepath.Join(s.store(), dir), 0o700); err != nil {
			return err
		}
	}
	os.Remove(filepath.Join(s.store(), gcPending))
	return nil
}

// Whether a rewrite left its garbage collection for the next cleanup
func (s *Store) pending() bool { return fsx.Exists(filepath.Join(s.store(), gcPending)) }

// Leaves the mark of a garbage collection left for the next cleanup
func (s *Store) markPending() {
	path := filepath.Join(s.store(), gcPending)
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.Close()
		now := time.Now()
		os.Chtimes(path, now, now)
	}
}

// Snapshots of the ref, oldest first
func (s *Store) commits(name string) ([]string, error) {
	out, err := s.must(step{}, "rev-list", "--reverse", name)
	if err != nil {
		return nil, err
	}
	commits := git.Lines(out)
	if len(commits) == 0 {
		return nil, errors.New("The checkpoints of " + name + " have no history that can be read.")
	}
	return commits, nil
}

// Builds the kept snapshots again on one another with their trees, dates and reasons, then moves the ref only if it did not move
// meanwhile; the garbage collected now, or left for the next cleanup
func (s *Store) rewrite(name string, original, keep []string, collect bool) error {
	parent := ""
	for _, sha := range keep {
		metadata, err := s.must(step{}, "log", "-1", "--format=%T%x00%aI%x00%cI%x00%s", sha)
		if err != nil {
			return err
		}
		fields := strings.SplitN(metadata, "\x00", 4)
		if len(fields) != 4 {
			return errors.New("The record of the checkpoint " + sha + " is not valid.")
		}
		args := []string{"commit-tree", fields[0], "--no-gpg-sign", "-m", fields[3]}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		if parent, err = s.must(step{env: map[string]string{"GIT_AUTHOR_DATE": fields[1], "GIT_COMMITTER_DATE": fields[2]}}, args...); err != nil {
			return err
		}
		if parent == "" {
			return errors.New("git made no checkpoint.")
		}
	}
	if parent == "" {
		return errors.New("The last checkpoint of a project cannot be removed.")
	}
	if _, err := s.must(step{}, "update-ref", name, parent, original[len(original)-1]); err != nil {
		return err
	}
	if collect {
		return s.reclaim()
	}
	s.markPending()
	return nil
}

// Keeps the newest snapshots of the ref within the count, leaving the garbage collection for later
func (s *Store) keepNewest(name string, count int) error {
	commits, err := s.commits(name)
	if err != nil {
		return err
	}
	if count = max(1, count); len(commits) > count {
		return s.rewrite(name, commits, commits[len(commits)-count:], false)
	}
	return nil
}

// Every project's ref
func (s *Store) refs() ([]string, error) {
	out, err := s.must(step{}, "for-each-ref", "--format=%(refname)", refPrefix)
	if err != nil {
		return nil, err
	}
	return git.Lines(out), nil
}

// Drops the oldest snapshot of every project once while the store is over the size, leaving the garbage collection for later
func (s *Store) dropRound(limit int64) (bool, error) {
	if limit <= 0 || size(s.store()) <= limit {
		return false, nil
	}
	names, err := s.refs()
	if err != nil {
		return false, err
	}
	changed := false
	for _, name := range names {
		commits, err := s.commits(name)
		if err != nil {
			return changed, err
		}
		if len(commits) > 1 {
			if err := s.rewrite(name, commits, commits[1:], false); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	return changed, nil
}

// Collects the garbage, then drops the oldest snapshot of each project in turn, measuring again after each, for at most twenty rounds:
// whether the store fits the size
func (s *Store) fit(limit int64) (bool, error) {
	if limit <= 0 || size(s.store()) <= limit {
		return true, nil
	}
	if err := s.reclaim(); err != nil {
		return false, err
	}
	if size(s.store()) <= limit {
		return true, nil
	}
	names, err := s.refs()
	if err != nil {
		return false, err
	}
	for range 20 {
		changed := false
		for _, name := range names {
			commits, err := s.commits(name)
			if err != nil {
				return false, err
			}
			if len(commits) <= 1 {
				continue
			}
			if err := s.rewrite(name, commits, commits[1:], true); err != nil {
				return false, err
			}
			changed = true
			if size(s.store()) <= limit {
				return true, nil
			}
		}
		if !changed {
			break
		}
	}
	return false, nil
}

// Keeps the project's snapshots within the count, and drops one round of the oldest when the store is over its size, after a snapshot
func (s *Store) trim(wd, name string) {
	if err := s.keepNewest(name, s.snapshots); err != nil {
		log.Warn().Err(err).Msg("Checkpoint pruning stopped")
		return
	}
	dropped, err := s.dropRound(int64(s.totalMB) * 1024 * 1024)
	if err != nil {
		log.Warn().Err(err).Msg("Checkpoint pruning stopped")
		return
	}
	if dropped {
		log.Info().Msgf("The checkpoint store passed %d MB, so the oldest snapshot of each project was dropped. The next prune frees the "+
			"space", s.totalMB)
	}
}

// What a cleanup took
type PruneOptions struct {
	// Projects not snapshotted for this long go, none for zero
	Retention time.Duration
	// Projects whose folder is gone go
	Orphans bool
	// Megabytes the store is brought within, none for zero
	MaxTotalMB int
	// Projects, by hash, whose folder being gone lets them go; nil lets every one
	Allow map[string]bool
}

// What a cleanup scanned, deleted and freed
type Pruned struct {
	Scanned int
	Orphans int
	Stale   int
	Errors  int
	Freed   int64
}

// Deletes the projects whose folder is gone and those not snapshotted for the retention, old archives, then collects the store's
// garbage and brings it within its size, under the store lock
func (s *Store) Prune(o PruneOptions) (Pruned, error) {
	var pruned Pruned
	if !fsx.Exists(s.base) {
		return pruned, nil
	}
	release, err := lock(s.base)
	if err != nil {
		pruned.Errors++
		log.Warn().Err(err).Msg("Checkpoint maintenance stopped")
		return pruned, nil
	}
	defer release()
	if err := s.prune(o, &pruned); err != nil {
		pruned.Errors++
		log.Warn().Err(err).Msg("Checkpoint maintenance stopped")
	}
	return pruned, nil
}

func (s *Store) prune(o PruneOptions, pruned *Pruned) error {
	before := size(s.base)
	cutoff := time.Now().Add(-o.Retention)
	entries, err := os.ReadDir(s.base)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(s.base, entry.Name())
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() || !strings.HasPrefix(entry.Name(), legacyPrefix) || o.Retention <= 0 || !info.ModTime().Before(cutoff) {
			continue
		}
		freed := size(path)
		if err := removeTree(path); err != nil {
			pruned.Errors++
			log.Warn().Err(err).Msg("Failed to delete legacy archive " + path)
			continue
		}
		pruned.Freed += freed
		pruned.Stale++
	}
	if !s.made() {
		pruned.Freed = max(pruned.Freed, before-size(s.base))
		return nil
	}
	git.SweepTemp(s.store(), git.StaleAge)
	deleted := false
	for _, meta := range s.projects() {
		pruned.Scanned++
		orphan := o.Orphans && (meta.Workdir == "" || gone(meta.Workdir, meta.ParentDev, meta.ParentIno))
		reason := ""
		switch {
		case orphan && (o.Allow == nil || o.Allow[meta.Hash]):
			reason = "orphan"
		case o.Retention > 0 && meta.Touched > 0 && meta.Touched < float64(cutoff.UnixNano())/1e9:
			reason = "stale"
		default:
			continue
		}
		if ok, _, _ := s.git(s.base, step{allowed: []int{128}}, "update-ref", "-d", ref(meta.Hash)); !ok {
			pruned.Errors++
			return nil
		}
		os.Remove(s.index(meta.Hash))
		os.Remove(s.meta(meta.Hash))
		os.Remove(s.ledgerPath(meta.Hash))
		deleted = true
		if reason == "orphan" {
			pruned.Orphans++
		} else {
			pruned.Stale++
		}
	}
	if err := s.settle(deleted, int64(o.MaxTotalMB)*1024*1024, pruned); err != nil {
		pruned.Errors++
		log.Warn().Err(err).Msg("Checkpoint pruning stopped")
	}
	pruned.Freed = max(pruned.Freed, before-size(s.base))
	return nil
}

// Collects the garbage after deletions or a rewrite that left it for later, then brings the store within the size, counting a size it
// can't reach as an error
func (s *Store) settle(deleted bool, limit int64, pruned *Pruned) error {
	if deleted || s.pending() {
		if err := s.reclaim(); err != nil {
			return err
		}
	}
	fits, err := s.fit(limit)
	if err != nil {
		return err
	}
	if !fits {
		pruned.Errors++
		log.Warn().Msg("Checkpoint store remains over its size cap; minimum history retained")
	}
	return nil
}

// Whether the folder was deleted beyond doubt: missing from a parent folder that is there, the same one it was when recorded when that
// is known, and holds something or is a mount point, so a volume not mounted now never counts as the folder gone
func gone(workdir string, dev, ino uint64) bool {
	path := filepath.Clean(workdir)
	if _, err := os.Stat(path); err == nil || !missing(err) {
		return false
	}
	parent := filepath.Dir(path)
	if parent == path || !fsx.IsDir(parent) {
		return false
	}
	if dev == 0 || ino == 0 {
		return false
	}
	if d, i, err := identity(parent); err != nil || d != dev || i != ino {
		return false
	}
	f, err := os.Open(parent)
	if err != nil {
		return false
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); err == nil {
		return true
	} else if !errors.Is(err, io.EOF) {
		return false
	}
	return mount(parent)
}

// Prunes at most once in the interval the settings set, claiming it in the marker before it runs, never deleting a project whose folder
// is gone: whether it ran, and what it took
func AutoPrune(cfg *config.Config) (bool, Pruned, error) {
	if !cfg.GetBool(checkpointsconfig.AutoPrune) {
		return false, Pruned{}, nil
	}
	s := Open(cfg)
	if !fsx.Exists(s.base) {
		return true, Pruned{}, nil
	}
	if !s.claim(cfg.GetDuration(checkpointsconfig.MinInterval)) {
		return false, Pruned{}, nil
	}
	pruned, err := s.Prune(PruneOptions{Retention: cfg.GetDuration(checkpointsconfig.Retention), MaxTotalMB: cfg.GetInt(checkpointsconfig.MaxTotalSize)})
	if err != nil {
		return true, pruned, err
	}
	if total := pruned.Orphans + pruned.Stale; total > 0 {
		log.Info().Str("profile", cfg.Profile()).Int("projects", total).Int("gone", pruned.Orphans).Int("old", pruned.Stale).
			Str("freed", strs.Size(float64(pruned.Freed))).Msg("Cleaned up old checkpoints")
	}
	return true, pruned, nil
}

// Claims the automatic cleanup for this run when none ran within the interval, writing the time in the marker under the lock of the store,
// so of two processes starting together only one cleans up
func (s *Store) claim(interval time.Duration) bool {
	release, err := lock(s.base)
	if err != nil {
		return false
	}
	defer release()
	marker := filepath.Join(s.base, pruneMarker)
	if raw, err := os.ReadFile(marker); err == nil {
		if last, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(string(raw), string(rune(0xfeff)))), 64); err == nil &&
			now()-last < interval.Seconds() {
			return false
		}
	}
	if err := fsx.Write(marker, []byte(strconv.FormatFloat(now(), 'f', -1, 64)), 0o600); err != nil {
		log.Debug().Err(err).Msg("Could not write the checkpoint cleanup marker")
	}
	return true
}

// Note naming the way out when snapshots are on and the bytes the checkpoint folder takes are at or above the store's size, empty otherwise
func (s *Store) footprint(taken int64) string {
	if !s.enabled || s.totalMB <= 0 || taken < int64(s.totalMB)*1024*1024 {
		return ""
	}
	return fmt.Sprintf("Checkpoints take up %s, more than the limit of %s. The newest checkpoint of each project is always kept. If you "+
		"don't use /rollback, turn off Save in /settings under Tools › Checkpoints and clear them in /checkpoints. If you do, lower "+
		"Retention or raise Disk there in /settings.", strs.Size(float64(taken)),
		s.told(checkpointsconfig.MaxTotalSize, strs.Size(float64(s.totalMB)*1024*1024)))
}

// One project of the store as its status shows it
type ProjectStatus struct {
	Hash    string
	Workdir string
	// Its folder is there now
	Exists  bool
	Created time.Time
	Touched time.Time
	Commits int
}

// One archive of what the folder held before the store was made
type Archive struct {
	Name     string
	Bytes    int64
	Modified time.Time
}

// What the profile's checkpoints take: the store, its projects and the archives
type Status struct {
	Base string
	// The checkpoint folder is there
	Exists      bool
	StoreBytes  int64
	LegacyBytes int64
	TotalBytes  int64
	Projects    []ProjectStatus
	Archives    []Archive
	// Note naming the way out when snapshots are on and the folder is at or above the store's size, empty otherwise
	Footprint string
}

func stamp(seconds float64) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(0, int64(seconds*1e9))
}

// Sizes of the store and the archives, every project with its count of snapshots, and the note of a store at or above its size: the
// sizes from one walk of the checkpoint folder, the counts several side by side and stopped once the context ends
func (s *Store) Status(ctx context.Context) Status {
	status := Status{Base: s.base, Exists: fsx.Exists(s.base)}
	if !status.Exists {
		return status
	}
	entries, _ := os.ReadDir(s.base)
	total, parts := tally(s.base, entries, func(name string) bool { return name == storeDir || strings.HasPrefix(name, legacyPrefix) })
	if fsx.Exists(s.store()) {
		bytes, listed := parts[storeDir]
		if !listed {
			bytes = size(s.store())
		}
		status.StoreBytes = bytes
		if s.made() {
			status.Projects = s.counted(ctx, s.projects())
		}
	}
	for _, entry := range entries {
		path := filepath.Join(s.base, entry.Name())
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() || !strings.HasPrefix(entry.Name(), legacyPrefix) {
			continue
		}
		bytes := parts[entry.Name()]
		status.LegacyBytes += bytes
		status.Archives = append(status.Archives, Archive{Name: entry.Name(), Bytes: bytes, Modified: info.ModTime()})
	}
	status.TotalBytes = total
	status.Footprint = s.footprint(total)
	return status
}

// Projects of the store, each with its count of snapshots and whether its folder is there, several counted side by side; a count git
// can't give, such as of a project with no snapshot or once the context ended, is none
func (s *Store) counted(ctx context.Context, metas []project) []ProjectStatus {
	if len(metas) == 0 {
		return nil
	}
	projects := make([]ProjectStatus, len(metas))
	slots := make(chan struct{}, max(1, min(8, runtime.NumCPU(), len(metas))))
	var wg sync.WaitGroup
	for i, meta := range metas {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			commits := 0
			if ok, out, _ := s.run(ctx, s.base, step{allowed: []int{128}}, "rev-list", "--count", ref(meta.Hash)); ok {
				commits, _ = strconv.Atoi(out)
			}
			projects[i] = ProjectStatus{Hash: meta.Hash, Workdir: meta.Workdir, Exists: meta.Workdir != "" && fsx.Exists(meta.Workdir),
				Created: stamp(meta.Created), Touched: stamp(meta.Touched), Commits: commits}
		})
	}
	wg.Wait()
	return projects
}

// Deletes the whole checkpoint folder, store and archives, under the store lock: the bytes it freed
func (s *Store) Clear() (int64, error) {
	if !fsx.Exists(s.base) {
		return 0, nil
	}
	freed := size(s.base)
	release, err := lock(s.base)
	if err != nil {
		return 0, err
	}
	defer release()
	if err := removeTree(s.base); err != nil {
		log.Warn().Err(err).Msg("Could not clear checkpoint base " + s.base)
		return 0, err
	}
	return freed, nil
}

// What clearing the archives did
type Cleared struct {
	Deleted int
	Freed   int64
	Errors  int
}

// Deletes every archive of what the folder held before the store was made, under the store lock
func (s *Store) ClearLegacy() Cleared {
	var cleared Cleared
	if !fsx.Exists(s.base) {
		return cleared
	}
	release, err := lock(s.base)
	if err != nil {
		cleared.Errors++
		log.Warn().Err(err).Msg("Could not clear legacy archives")
		return cleared
	}
	defer release()
	entries, err := os.ReadDir(s.base)
	if err != nil {
		cleared.Errors++
		log.Warn().Err(err).Msg("Could not clear legacy archives")
		return cleared
	}
	for _, entry := range entries {
		path := filepath.Join(s.base, entry.Name())
		if !strings.HasPrefix(entry.Name(), legacyPrefix) || !fsx.IsDir(path) {
			continue
		}
		freed := size(path)
		if err := removeTree(path); err != nil {
			cleared.Errors++
			log.Warn().Err(err).Msg("Could not delete legacy archive " + path)
			continue
		}
		cleared.Freed += freed
		cleared.Deleted++
	}
	return cleared
}
