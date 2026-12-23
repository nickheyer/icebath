package sessions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// vacuumTick is how often foreground vacuum reports elapsed time.
const vacuumTick = time.Second

func (s *store) Maintain(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	for _, t := range tasks() {
		if t.kind == r.GetTask() {
			return t.run(s, ctx, r, progress)
		}
	}
	return errors.New("Unknown maintenance task.")
}

// bytesOf formats a byte count as a human-readable size.
func bytesOf(n int64) string {
	return strs.Size(float64(n))
}

func size(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// optimize merges search indexes and vacuums the database when no other connection
// or process holds it (unless forced). It reports logical page sizes to avoid WAL lag.
func (s *store) optimize(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	path, err := s.openPath(ctx)
	if err != nil {
		return err
	}
	if refused := refusal("Freeing space", path, s.vacuumBlockers(path), r.GetForce()); refused != "" {
		return &sessions.HeldError{Text: refused}
	}
	if !r.GetForce() && s.writerElsewhere(ctx) {
		return &sessions.HeldError{Text: fmt.Sprintf("Freeing space did not start because another connection is writing to %s.\n"+
			"Modifying the database while another process writes to it can interrupt active agents. No data was lost.\n"+
			"Stop the other icebath servers and the programs that embed one first, then try again.", path)}
	}
	before := size(path)
	progress("Merging the search index and compacting the session database...", sessions.ToneSaid)
	merged, err := s.vacuum(ctx)
	if err != nil {
		return fmt.Errorf("Could not compact the session database: %s", strs.Sentence(err.Error()))
	}
	after := size(path)
	if logical, ok := s.logicalSize(ctx); ok {
		after = logical
	}
	progress("Merged "+strs.Count(merged, "search index")+".", sessions.ToneGood)
	change := "freeing " + bytesOf(before-after)
	if after > before {
		change = "growing by " + bytesOf(after-before)
	}
	progress(fmt.Sprintf("Database size changed from %s to %s (%s).", bytesOf(before), bytesOf(after), change), sessions.ToneSaid)
	return nil
}

// searchWork describes pending maintenance required on the search indexes.
type searchWork struct {
	// stale indicates indexes are detached after corruption.
	stale bool
	// remake explains why indexes must be recreated, or empty if intact.
	remake string
	// resume describes an interrupted backfill, or empty if none.
	resume string
	// trash indicates old index shadow tables are awaiting cleanup.
	trash bool
}

// reason returns a clause explaining why index maintenance is needed, or empty if none.
func (w searchWork) reason() string {
	switch {
	case w.stale:
		return "the search index was detached after corruption"
	case w.remake != "":
		return w.remake
	case w.resume != "":
		return w.resume
	case w.trash:
		return "an earlier search index replacement is still being cleared"
	}
	return ""
}

// searchWork inspects q to determine what search index work is pending.
func (s *store) searchWork(ctx context.Context, q querier) (searchWork, error) {
	var w searchWork
	var err error
	if _, w.stale, err = meta(ctx, q, staleKey); err != nil {
		return w, err
	}
	wordRunning := false
	for _, b := range []struct{ prefix, text string }{
		{wordBackfill, "an earlier rebuild was interrupted"},
		{trigramBackfill, "an earlier East Asian search index rebuild was interrupted"},
		{bigramBackfill, "an earlier East Asian word index rebuild was interrupted"},
	} {
		_, _, running, err := progressOf(ctx, q, b.prefix)
		if err != nil {
			return w, err
		}
		wordRunning = wordRunning || running && b.prefix == wordBackfill
		if running && w.resume == "" {
			w.resume = b.text
		}
	}
	if w.remake, err = s.missingIndex(ctx, q, wordRunning); err != nil {
		return w, err
	}
	w.trash, err = trashed(ctx, q)
	return w, err
}

// missingIndex reports why search indexes need recreation, or empty if complete.
func (s *store) missingIndex(ctx context.Context, q querier, wordRunning bool) (string, error) {
	present := func(table string) (bool, error) {
		var n int
		err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n)
		return n > 0, err
	}
	if there, err := present(wordIndex.table); err != nil || !there {
		return "the search index is missing", err
	}
	var messages, indexed int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages)`).Scan(&messages); err != nil {
		return "", err
	}
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages_fts_docsize)`).Scan(&indexed); err != nil {
		return "", err
	}
	if messages > 0 && indexed == 0 && !wordRunning {
		return "the search index is empty while messages exist", nil
	}
	if !s.config.GetBool(sqliteconfig.CJKFTS) {
		return "", nil
	}
	if there, err := present(trigramIndex.table); err != nil || !there {
		return "the East Asian text search index is missing", err
	}
	if there, err := present(bigramIndex.table); err != nil || !there {
		return "the East Asian word search index is missing", err
	}
	return "", nil
}

// freeSpace returns free bytes on path's filesystem, or false if unavailable.
func freeSpace(path string) (int64, bool) {
	free, _, ok := fsx.Disk(path)
	return free, ok
}

func (s *store) optimizeStorage(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	db, done, err := s.read(ctx)
	if err != nil {
		return err
	}
	work, err := s.searchWork(ctx, db)
	done()
	if err != nil {
		return err
	}
	drift := work.reason()
	if drift == "" {
		return &sessions.Unneeded{Text: "The search index is healthy; nothing to do."}
	}
	path, err := s.openPath(ctx)
	if err != nil {
		return err
	}
	if refused := refusal("Rebuilding the search index", path, foreignHolders(path), r.GetForce()); refused != "" {
		return &sessions.HeldError{Text: refused}
	}
	current := size(path)
	need := current
	label := ", including compaction"
	if r.GetNoVacuum() {
		need, label = current*3/10, ""
	}
	if r.GetDryRun() {
		progress("The search index for "+path+" needs rebuilding because "+drift+".", sessions.ToneSaid)
		progress("  Current database size: "+bytesOf(current)+".", sessions.ToneSaid)
		if free, ok := freeSpace(filepath.Dir(path)); ok {
			progress(fmt.Sprintf("  Disk free: %s; rebuild requires roughly %s%s.", bytesOf(free), bytesOf(need), label), sessions.ToneSaid)
			if free < need {
				return errors.New("Not enough free disk space to rebuild safely. Free some space, or rebuild without compacting afterwards.")
			}
		}
		if current > 500<<20 {
			progress("  The database is large, so rebuilding may take a while.", sessions.ToneSaid)
		}
		return nil
	}
	if err := s.optimizeSearch(ctx, !r.GetNoVacuum(), progress); err != nil {
		return err
	}
	after := size(path)
	if logical, ok := s.logicalSize(ctx); ok {
		after = logical
	}
	progress("Rebuilt the search index.", sessions.ToneGood)
	progress(fmt.Sprintf("  Database size changed from %s to %s.", bytesOf(current), bytesOf(after)), sessions.ToneSaid)
	if r.GetNoVacuum() {
		progress("  Database was not compacted. Run /storage optimize later to reclaim disk space.", sessions.ToneSaid)
	}
	return nil
}

// optimizeSearch rebuilds or resumes search indexes to completion under the rebuild lock,
// clears replaced shadow tables, and optionally vacuums if no other process uses the database.
func (s *store) optimizeSearch(ctx context.Context, vacuum bool, progress sessions.Progress) error {
	path, err := s.openPath(ctx)
	if err != nil {
		return err
	}
	// Serialize rebuilds across processes; background servers acquire the same lock.
	release, admitted := admission(ctx, path, rebuildWait)
	if !admitted {
		return errors.New("Another icebath process is rebuilding the search index. Run this again once it finishes.")
	}
	err = func() error {
		defer release()
		db, done, err := s.read(ctx)
		if err != nil {
			return err
		}
		work, err := s.searchWork(ctx, db)
		done()
		if err != nil {
			return err
		}
		switch {
		case work.stale || work.remake != "":
			progress("  Rebuilding the search index...", sessions.ToneSaid)
			if err := s.reindex(ctx); err != nil {
				return err
			}
		case work.resume != "":
			progress("  Resuming interrupted rebuild...", sessions.ToneSaid)
		}
		last := time.Time{}
		if err := s.fill(ctx, false, func(label string, indexed, total int64, slow bool) {
			if time.Since(last) >= time.Second || indexed >= total {
				last = time.Now()
				progress(slowed(filled(label, indexed, total), slow), sessions.ToneSaid)
			}
		}); err != nil {
			return err
		}
		last = time.Time{}
		return s.tearDown(ctx, false, func(at trashProgress, slow bool) {
			if time.Since(last) >= time.Second || at.cleared >= at.total {
				last = time.Now()
				progress(slowed(trashLine(at), slow), sessions.ToneSaid)
			}
		})
	}()
	if err != nil {
		return fmt.Errorf("Could not rebuild the search index: %s\nNo data was lost. Run the rebuild again to continue.", strs.Sentence(err.Error()))
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return err
	}
	left, err := s.searchWork(ctx, db)
	done()
	if err != nil {
		return err
	}
	if reason := left.reason(); reason != "" {
		return fmt.Errorf("Search index rebuild did not finish because another process modified the index (%s). No data "+
			"was lost. Run the rebuild again to finish.", reason)
	}
	if !vacuum {
		return nil
	}
	// VACUUM holds the write lock long enough to time out concurrent writers.
	if len(s.vacuumBlockers(path)) > 0 || s.writerElsewhere(ctx) {
		log.Info().Str("path", path).Msg("Skipped VACUUM after search index rebuild because another process is using the database")
		progress("  Database was not compacted because another process is using it. Run /storage optimize once closed to "+
			"reclaim disk space.", sessions.ToneWarn)
		return nil
	}
	stop := s.vacuumTicks(ctx, progress)
	_, err = s.vacuum(ctx)
	stop()
	if err != nil {
		log.Warn().Err(err).Msg("VACUUM after search index rebuild failed")
		progress("  Could not compact the database: "+strs.Sentence(err.Error())+" The search index is rebuilt. Use Free space in "+
			"/storage later to reclaim disk space.", sessions.ToneWarn)
	}
	return nil
}

// slowed appends a concurrency notice to line when slow is true.
func slowed(line string, slow bool) string {
	if !slow {
		return line
	}
	return strings.TrimSuffix(line, ".") + " (throttled while another process uses the database)."
}

// trashLine formats progress for clearing replaced index shadow tables.
func trashLine(at trashProgress) string {
	percent := int64(100)
	if at.total > 0 {
		percent = min(100, at.cleared*100/at.total)
	}
	return fmt.Sprintf("  Clearing the replaced search index: table %d of %d, %d%% done, %s of %s rows.", at.place, at.tables, percent,
		strs.Number(float64(min(at.cleared, at.total))), strs.Number(float64(at.total)))
}

// vacuumTicks logs periodic elapsed time and estimated compaction size to progress until the returned stop func is called.
func (s *store) vacuumTicks(ctx context.Context, progress sessions.Progress) func() {
	var pages, pageSize, free int64
	known := false
	if db, done, err := s.read(ctx); err == nil {
		known = db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages) == nil && db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize) == nil &&
			db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&free) == nil
		done()
	}
	started := time.Now()
	line := func() string {
		elapsed := time.Since(started)
		text := fmt.Sprintf("  Compacting the database: %dm %02ds elapsed", int(elapsed.Minutes()), int(elapsed.Seconds())%60)
		if known {
			text += fmt.Sprintf(", shrinking from %s to roughly %s", bytesOf(pages*pageSize), bytesOf((pages-free)*pageSize))
		}
		return text + "."
	}
	progress(line(), sessions.ToneSaid)
	quit, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		ticker := time.NewTicker(vacuumTick)
		defer ticker.Stop()
		for {
			select {
			case <-quit:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				progress(line(), sessions.ToneSaid)
			}
		}
	}()
	return func() {
		close(quit)
		<-ended
	}
}

// orphans restores chat identities on orphaned chat app sessions by matching their prior keyed sessions.
func (s *store) orphans(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	repair := routing{s}
	// Default to OrphanGap when GapSeconds is unset; honor explicit values verbatim (like max_gap_s).
	gap := sessions.OrphanGap
	if r.GapSeconds != nil {
		gap = time.Duration(r.GetGapSeconds()) * time.Second
	}
	found, err := repair.Orphans(ctx, r.GetProfile(), gap)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return &sessions.Unneeded{Text: "No chat app session is missing its chat identity."}
	}
	var adoptable []sessions.Orphan
	for _, orphan := range found {
		named := orphan.ID + " (" + orphan.Surface + ", " + strs.Count(orphan.Messages, "message") + ")"
		if !orphan.Adoptable {
			progress(named+" cannot be repaired: "+orphan.Reason+".", sessions.ToneWarn)
			continue
		}
		progress(named+" adopts chat key "+orphan.Key+" from "+orphan.Donor+" (matched by "+orphan.Evidence+").", sessions.ToneSaid)
		adoptable = append(adoptable, orphan)
	}
	if len(adoptable) == 0 {
		return &sessions.Unneeded{Text: strs.Count(len(found), "session") + " lost its chat identity, and none can be repaired safely."}
	}
	if r.GetDryRun() {
		progress(fmt.Sprintf("%d of %s can be repaired. Re-run without dry run to apply.", len(adoptable),
			strs.Count(len(found), "session")), sessions.ToneGood)
		return nil
	}
	repaired := 0
	for _, orphan := range adoptable {
		took, err := repair.AdoptOrphan(ctx, r.GetProfile(), orphan.ID, orphan.Donor)
		if err != nil {
			return err
		}
		if !took {
			progress(orphan.ID+" was not repaired because it or "+orphan.Donor+" changed since inspection.", sessions.ToneWarn)
			continue
		}
		repaired++
		progress(orphan.ID+" now has chat key "+orphan.Key+".", sessions.ToneGood)
	}
	tone := sessions.ToneGood
	if repaired < len(adoptable) {
		tone = sessions.ToneWarn
	}
	progress(fmt.Sprintf("Repaired %d of %s.", repaired, strs.Count(len(adoptable), "session")), tone)
	return nil
}

// target resolves the database file path from the request, defaulting to the configured path.
func (s *store) target(r *sessionsv1.MaintainRequest) (string, error) {
	path := fsx.ExpandHome(strings.TrimSpace(r.GetPath()))
	switch {
	case path == "":
		return s.file()
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("%s is not an absolute path. Provide a database path starting with / or ~.", path)
	}
	return filepath.Clean(path), nil
}

// task pairs a maintenance task kind with its handler method.
type task struct {
	kind sessionsv1.Task
	run  func(*store, context.Context, *sessionsv1.MaintainRequest, sessions.Progress) error
}

// tasks lists all maintenance tasks supported by Maintain.
func tasks() []task {
	return []task{
		{sessionsv1.Task_TASK_OPTIMIZE, (*store).optimize},
		{sessionsv1.Task_TASK_OPTIMIZE_STORAGE, (*store).optimizeStorage},
		{sessionsv1.Task_TASK_REPAIR, (*store).repair},
		{sessionsv1.Task_TASK_RECOVER, (*store).recover},
		{sessionsv1.Task_TASK_JOURNAL_MODE, (*store).journalMode},
		{sessionsv1.Task_TASK_ORPHANS, (*store).orphans},
		{sessionsv1.Task_TASK_RETITLE_SKILLS, (*store).retitleSkills},
		{sessionsv1.Task_TASK_DELETE_EMPTY, (*store).deleteEmpty},
		{sessionsv1.Task_TASK_SWEEP_EMPTY, (*store).SweepEmpty},
		{sessionsv1.Task_TASK_BARE_MARKERS, (*store).bareMarkers},
	}
}
