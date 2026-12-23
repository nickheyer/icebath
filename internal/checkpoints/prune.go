package checkpoints

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// must executes a git command during history rewrite and fails the prune on error.
func (s *Store) must(st step, args ...string) (string, error) {
	ok, out, errs := s.git(s.base, st, args...)
	if !ok {
		return "", fmt.Errorf("`git %s` failed for checkpoints: %s", args[0], errs)
	}
	return out, nil
}

// reclaim expires reflogs, runs git gc, recreates bare repo directories, and clears the pending marker.
// Store objects needed by active marks are temporarily pinned while gc deletes unreachable objects.
func (s *Store) reclaim() error {
	if _, err := s.must(step{}, "reflog", "expire", "--expire=now", "--all"); err != nil {
		return err
	}
	if err := s.pin(); err != nil {
		return err
	}
	defer s.unpin()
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

// pending reports whether a previous rewrite deferred garbage collection.
func (s *Store) pending() bool { return fsx.Exists(filepath.Join(s.store(), gcPending)) }

// markPending creates the marker file indicating deferred garbage collection.
func (s *Store) markPending() {
	path := filepath.Join(s.store(), gcPending)
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.Close()
		now := time.Now()
		os.Chtimes(path, now, now)
	}
}

// commits returns all commit SHAs for ref name, oldest first.
func (s *Store) commits(name string) ([]string, error) {
	out, err := s.must(step{}, "rev-list", "--reverse", name)
	if err != nil {
		return nil, err
	}
	commits := git.Lines(out)
	if len(commits) == 0 {
		return nil, errors.New("Checkpoint ref " + name + " is empty.")
	}
	return commits, nil
}

// rewrite replays the kept commits with their trees, dates, and messages, then updates the ref if unchanged.
func (s *Store) rewrite(name string, original, keep []string, collect bool) error {
	parent := ""
	replayed := map[string]string{}
	for _, sha := range keep {
		// Replays the full commit message because trailing lines record excluded paths.
		metadata, err := s.must(step{}, "log", "-1", "--format=%T%x00%aI%x00%cI%x00%B", sha)
		if err != nil {
			return err
		}
		fields := strings.SplitN(metadata, "\x00", 4)
		if len(fields) != 4 {
			return errors.New("Invalid checkpoint record " + sha + ".")
		}
		args := []string{"commit-tree", fields[0], "--no-gpg-sign", "-F", "-"}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		replay := step{env: map[string]string{"GIT_AUTHOR_DATE": fields[1], "GIT_COMMITTER_DATE": fields[2]}, input: []byte(fields[3] + "\n")}
		if parent, err = s.must(replay, args...); err != nil {
			return err
		}
		if parent == "" {
			return errors.New("git did not create a checkpoint.")
		}
		replayed[sha] = parent
	}
	if parent == "" {
		return errors.New("Cannot remove a project's last checkpoint.")
	}
	if _, err := s.must(step{}, "update-ref", name, parent, original[len(original)-1]); err != nil {
		return err
	}
	s.realias(strings.TrimPrefix(name, refPrefix+"/"), replayed)
	if collect {
		return s.reclaim()
	}
	s.markPending()
	return nil
}

// aliasPath returns the file mapping pre-replay checkpoint IDs for project to their current replayed IDs.
func (s *Store) aliasPath(project string) string {
	return filepath.Join(s.store(), aliasDir, project+".json")
}

// realias updates the project's checkpoint ID alias map under the store lock after history replay.
// Earlier checkpoint IDs (such as safety checkpoints printed by /rollback) stay resolvable even after gc collects the old commits.
// Chained replays update existing aliases to the newest ID and drop aliases for pruned checkpoints.
func (s *Store) realias(project string, replayed map[string]string) {
	path := s.aliasPath(project)
	known, err := fsx.ReadJSON[map[string]string](path)
	if err != nil {
		log.Warn().Err(err).Str("aliases", path).Msg("Could not read previous checkpoint IDs, rewriting the alias map")
	}
	next := maps.Clone(replayed)
	for earlier, was := range known {
		if now, kept := replayed[was]; kept {
			next[earlier] = now
		}
	}
	data, err := json.Marshal(next)
	if err == nil {
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			err = fsx.Write(path, data, 0o600)
		}
	}
	if err != nil {
		log.Warn().Err(err).Str("aliases", path).Msg("Could not save updated IDs for replayed checkpoints")
	}
}

// aliased resolves a full or prefix pre-replay checkpoint ID to its current replayed ID, or returns "" if absent or ambiguous.
func (s *Store) aliased(project, reference string) string {
	known, err := fsx.ReadJSON[map[string]string](s.aliasPath(project))
	if err != nil || reference == "" {
		return ""
	}
	reference = strings.ToLower(strings.TrimSpace(reference))
	found := ""
	for earlier, now := range known {
		if !strings.HasPrefix(earlier, reference) {
			continue
		}
		if found != "" && found != now {
			return ""
		}
		found = now
	}
	return found
}

// keepNewest trims ref name to the newest count snapshots, deferring garbage collection.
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

// refs lists all project checkpoint refs in the store.
func (s *Store) refs() ([]string, error) {
	out, err := s.must(step{}, "for-each-ref", "--format=%(refname)", refPrefix)
	if err != nil {
		return nil, err
	}
	return git.Lines(out), nil
}

// dropRound drops the oldest snapshot from each project once if the store exceeds limit, deferring garbage collection.
// If pending garbage from an earlier rewrite or canceled restore pushes the store over limit, it runs gc first and skips dropping
// snapshots if that frees enough space. Marks never write to the store, so gc does not run on tool calls unless already pending.
func (s *Store) dropRound(limit int64) (bool, error) {
	if limit <= 0 || size(s.store()) <= limit {
		return false, nil
	}
	if s.pending() {
		if err := s.reclaim(); err != nil {
			return false, err
		}
		if size(s.store()) <= limit {
			return false, nil
		}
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

// fit reclaims garbage and drops the oldest snapshot from each project until the store fits within limit (up to 20 rounds).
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

// trim enforces the per-project snapshot limit and drops one round of oldest snapshots if the store exceeds totalMB.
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
		log.Info().Msgf("Checkpoint store exceeded %d MB; dropped the oldest snapshot from each project (space will be freed on next prune).", s.totalMB)
	}
}

// PruneOptions configures Store.Prune.
type PruneOptions struct {
	// Delete projects not snapshotted within this duration (0 keeps them whatever their age).
	Retention time.Duration
	// Target store size limit in MB (0 sets no limit).
	MaxTotalMB int
	// Hashes of projects whose folder is gone that may be deleted. A project is deleted for a gone folder only when it is named here,
	// because a folder looks gone while its drive, network share or VPN is disconnected.
	Confirmed map[string]bool
	// Report what would be deleted and delete nothing.
	DryRun bool
}

// Pruned summarizes the results of a Store.Prune run.
type Pruned struct {
	// Projects looked at
	Scanned int
	// Projects deleted, or in a dry run that would be, because their folder is gone and they were confirmed
	Orphans int
	// Projects and legacy archives deleted, or in a dry run that would be, because nothing was saved in them for the retention period
	Stale int
	// Deletions that failed
	Errors int
	// Bytes freed, or in a dry run the bytes of the legacy archives that would go
	Freed int64
	// Projects whose folder is gone that were kept because they were not confirmed
	Missing []ProjectStatus
	// Projects deleted, or in a dry run the ones that would be
	Deleted []ProjectStatus
	// In a dry run, bytes the store is over its size limit, which a prune frees by dropping the oldest checkpoints
	Over int64
}

// Prune removes stale archives, confirmed orphan or stale projects, reclaims garbage, and enforces the store size limit. A dry run only
// reports what it would remove.
func (s *Store) Prune(o PruneOptions) (Pruned, error) {
	var pruned Pruned
	if !fsx.Exists(s.base) {
		return pruned, nil
	}
	release, err := lock(context.Background(), s.base)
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
		if o.DryRun {
			pruned.Freed += freed
			pruned.Stale++
			continue
		}
		if err := removeTree(path); err != nil {
			pruned.Errors++
			log.Warn().Err(err).Msg("Failed to delete archive " + path)
			continue
		}
		pruned.Freed += freed
		pruned.Stale++
	}
	if !s.made() {
		if !o.DryRun {
			pruned.Freed = max(pruned.Freed, before-size(s.base))
		}
		return nil
	}
	// Every project is judged before anything changes, so what goes and what stays is known, with its checkpoint count, in a dry run too.
	var missing, doomed []project
	reasons := map[string]string{}
	for _, meta := range s.projects() {
		pruned.Scanned++
		switch why := verdict(o, cutoff, meta); why {
		case "orphan", "stale":
			doomed = append(doomed, meta)
			reasons[meta.Hash] = why
		case "missing":
			missing = append(missing, meta)
		}
	}
	pruned.Missing, pruned.Deleted = s.counted(context.Background(), missing), s.counted(context.Background(), doomed)
	if o.DryRun {
		for _, why := range reasons {
			if why == "orphan" {
				pruned.Orphans++
			} else {
				pruned.Stale++
			}
		}
		if limit := int64(o.MaxTotalMB) * 1024 * 1024; limit > 0 {
			pruned.Over = max(0, size(s.store())-limit)
		}
		return nil
	}
	// Expire stale background command records and their marks before sweeping unreferenced marks.
	s.expireHeld()
	s.sweepMarks()
	git.SweepTemp(s.store(), git.StaleAge)
	// Clear stale commit-graph and pack lock files left if an earlier git gc was killed.
	git.SweepObjectLocks(s.store())
	deleted := false
	for i, meta := range doomed {
		if ok, _, _ := s.git(s.base, step{allowed: []int{128}}, "update-ref", "-d", ref(meta.Hash)); !ok {
			pruned.Errors++
			pruned.Deleted = pruned.Deleted[:i]
			return nil
		}
		os.Remove(s.index(meta.Hash))
		os.Remove(s.meta(meta.Hash))
		os.Remove(s.ledgerPath(meta.Hash))
		os.Remove(s.aliasPath(meta.Hash))
		deleted = true
		if reasons[meta.Hash] == "orphan" {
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

// verdict says why a prune with o deletes meta: "orphan" for a project whose folder is gone and that o confirms, "stale" for one nothing
// was saved in since cutoff, "missing" for one whose folder is gone that o does not confirm, which stays, or "" for one that stays.
func verdict(o PruneOptions, cutoff time.Time, meta project) string {
	orphan := meta.Workdir == "" || gone(meta.Workdir, meta.ParentDev, meta.ParentIno)
	switch {
	case orphan && o.Confirmed[meta.Hash]:
		return "orphan"
	case o.Retention > 0 && meta.Touched > 0 && meta.Touched < float64(cutoff.UnixNano())/1e9:
		return "stale"
	case orphan:
		return "missing"
	}
	return ""
}

// settle runs garbage collection if needed and trims the store to fit within limit.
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
		log.Warn().Msg("Checkpoint store remains over its size cap with minimum history retained")
	}
	return nil
}

// gone reports whether workdir was deleted rather than residing on an unmounted volume.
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

// AutoPrune runs periodic cleanup when enabled, pruning stale projects at most once per configured interval.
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

// claim records the cleanup timestamp under the store lock so concurrent startups prune at most once per interval.
func (s *Store) claim(interval time.Duration) bool {
	release, err := lock(context.Background(), s.base)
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

// footprint returns a warning if checkpoint storage exceeds the configured limit.
func (s *Store) footprint(taken int64) string {
	if !s.enabled || s.totalMB <= 0 || taken < int64(s.totalMB)*1024*1024 {
		return ""
	}
	return fmt.Sprintf("Checkpoints use %s, more than the %s limit. Each project's newest checkpoint is always kept. If you "+
		"don't use /rollback, disable checkpoints in /settings under Tools › Checkpoints and delete them with /checkpoints clear. "+
		"Otherwise, free space now with /checkpoints prune, and lower Retention or raise Disk limit in /settings.", strs.Size(float64(taken)),
		s.told(checkpointsconfig.MaxTotalSize, strs.Size(float64(s.totalMB)*1024*1024)))
}

// ProjectStatus describes a tracked project in the checkpoint store.
type ProjectStatus struct {
	Hash    string
	Workdir string
	// Whether the project directory currently exists.
	Exists  bool
	Created time.Time
	Touched time.Time
	Commits int
}

// Archive describes a pre-existing directory archived during store initialization.
type Archive struct {
	Name     string
	Bytes    int64
	Modified time.Time
}

// Status summarizes the checkpoint store, tracked projects, and archives.
type Status struct {
	Base string
	// Whether the checkpoint directory exists.
	Exists      bool
	StoreBytes  int64
	LegacyBytes int64
	TotalBytes  int64
	Projects    []ProjectStatus
	Archives    []Archive
	// Warning message if storage exceeds the configured limit.
	Footprint string
}

func stamp(seconds float64) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(0, int64(seconds*1e9))
}

// Status collects store sizes, project snapshot counts, and archive details.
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

// counted counts commits for each project in parallel, returning 0 if git fails or ctx is canceled.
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

// Clear deletes the entire checkpoint directory under the store lock and returns bytes freed.
func (s *Store) Clear() (int64, error) {
	if !fsx.Exists(s.base) {
		return 0, nil
	}
	freed := size(s.base)
	release, err := lock(context.Background(), s.base)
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

// Cleared summarizes the results of ClearLegacy.
type Cleared struct {
	Deleted int
	Freed   int64
	Errors  int
}

// ClearLegacy deletes all pre-existing archive directories under the store lock.
func (s *Store) ClearLegacy() Cleared {
	var cleared Cleared
	if !fsx.Exists(s.base) {
		return cleared
	}
	release, err := lock(context.Background(), s.base)
	if err != nil {
		cleared.Errors++
		log.Warn().Err(err).Msg("Could not clear archived checkpoint directories")
		return cleared
	}
	defer release()
	entries, err := os.ReadDir(s.base)
	if err != nil {
		cleared.Errors++
		log.Warn().Err(err).Msg("Could not clear archived checkpoint directories")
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
			log.Warn().Err(err).Msg("Could not delete archive " + path)
			continue
		}
		cleared.Freed += freed
		cleared.Deleted++
	}
	return cleared
}
