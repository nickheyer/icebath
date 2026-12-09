package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// staleMarker matches assistant reply text that is only a bracketed tool name. Tool-call templates in older local models leave such replies
var staleMarker = regexp.MustCompile(`^\[[A-Za-z_][A-Za-z0-9_.-]*\]$`)

// vacuumTick is how often a vacuum in the foreground tells how long it has run. A VACUUM is one statement, so the time it has run is all
// it can show while it runs
const vacuumTick = time.Second

func (s *store) Maintain(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	for _, t := range tasks() {
		if t.kind == r.GetTask() {
			return t.run(s, ctx, r, progress)
		}
	}
	return errors.New("Unknown maintenance task.")
}

// bytesOf writes a byte count in words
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

// optimize frees space: it merges the search indexes and rewrites the file, once no other holder of the file is there and no other
// connection writes to it, which force goes past. The sizes it tells are the page counts, which a checkpoint that another reader holds
// off can't make lag behind
func (s *store) optimize(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	path, err := s.openPath(ctx)
	if err != nil {
		return err
	}
	if refused := refusal("Freeing space", path, s.vacuumBlockers(path), r.GetForce()); refused != "" {
		return &sessions.HeldError{Text: refused}
	}
	if !r.GetForce() && s.writerElsewhere(ctx) {
		return &sessions.HeldError{Text: fmt.Sprintf("Freeing space did not start, because another connection is writing to %s.\n"+
			"Changing the database while another process writes to it can stop every agent from replying. Nothing was lost.\n"+
			"Quit the other icebath terminals and servers first, then try again.", path)}
	}
	before := size(path)
	progress("Tidying the search index and compacting the session database...", sessions.ToneSaid)
	merged, err := s.vacuum(ctx)
	if err != nil {
		return fmt.Errorf("The session database could not be compacted: %s", strs.Sentence(err.Error()))
	}
	after := size(path)
	if logical, ok := s.logicalSize(ctx); ok {
		after = logical
	}
	progress("Tidied "+strs.Count(merged, "search index")+".", sessions.ToneGood)
	change := "which freed " + bytesOf(before-after)
	if after > before {
		change = "which grew it by " + bytesOf(after-before)
	}
	progress(fmt.Sprintf("The database went from %s to %s, %s.", bytesOf(before), bytesOf(after), change), sessions.ToneSaid)
	return nil
}

// searchWork is what the search indexes need before every search is answered from them alone
type searchWork struct {
	// stale is set while the indexes are detached after damage
	stale bool
	// remake says why the indexes need making again, empty when they don't
	remake string
	// resume says which backfill an earlier rebuild left unfinished, empty when none did
	resume string
	// trash is set while data tables that a replaced index left behind wait to be cleared
	trash bool
}

// reason words the work for a sentence that goes on after because, empty when there is none
func (w searchWork) reason() string {
	switch {
	case w.stale:
		return "the search index was set aside after damage"
	case w.remake != "":
		return w.remake
	case w.resume != "":
		return w.resume
	case w.trash:
		return "an earlier replacement of the search index is still being cleared"
	}
	return ""
}

// searchWork reads what the search indexes need from the querier's view of the file
func (s *store) searchWork(ctx context.Context, q querier) (searchWork, error) {
	var w searchWork
	var err error
	if _, w.stale, err = meta(ctx, q, staleKey); err != nil {
		return w, err
	}
	wordRunning := false
	for _, b := range []struct{ prefix, text string }{
		{wordBackfill, "an earlier rebuild was interrupted"},
		{trigramBackfill, "an earlier search index rebuild for East Asian text was interrupted"},
		{bigramBackfill, "an earlier search index rebuild for East Asian words was interrupted"},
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

// missingIndex says why the indexes need making again: an index the settings ask for has no table, or the word index is empty beside
// stored messages while no backfill of it runs. Empty when neither is so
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
		return "the search index is empty while messages are saved", nil
	}
	if !s.config.GetBool(sqliteconfig.CJKFTS) {
		return "", nil
	}
	if there, err := present(trigramIndex.table); err != nil || !there {
		return "the search index for East Asian text is missing", err
	}
	if there, err := present(bigramIndex.table); err != nil || !there {
		return "the search index for East Asian words is missing", err
	}
	return "", nil
}

// freeSpace returns the free bytes on the path's file system, and false when they cannot be read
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
		return &sessions.Unneeded{Text: "The search index is in good shape, so there is nothing to do."}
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
	label := ", compacting included"
	if r.GetNoVacuum() {
		need, label = current*3/10, ""
	}
	if r.GetDryRun() {
		progress("The search index of "+path+" needs a rebuild, because "+drift+".", sessions.ToneSaid)
		progress("  The database takes "+bytesOf(current)+" now.", sessions.ToneSaid)
		if free, ok := freeSpace(filepath.Dir(path)); ok {
			progress(fmt.Sprintf("  The disk has %s free, and the rebuild needs about %s%s.", bytesOf(free), bytesOf(need), label), sessions.ToneSaid)
			if free < need {
				return errors.New("The disk lacks the space to finish safely. Free some space, or rebuild without compacting the database " +
					"afterwards, which needs less.")
			}
		}
		if current > 500<<20 {
			progress("  The database is large, so the rebuild may take a while.", sessions.ToneSaid)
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
	progress(fmt.Sprintf("  The database went from %s to %s.", bytesOf(current), bytesOf(after)), sessions.ToneSaid)
	if r.GetNoVacuum() {
		progress("  The database was not compacted. Use Free space in /storage later to give the freed space back to the disk.", sessions.ToneSaid)
	}
	return nil
}

// optimizeSearch brings the search indexes to the current layout in the foreground and to the end, under the rebuild lock: indexes
// detached, missing or empty beside stored messages are made again, a backfill an earlier rebuild left unfinished continues from where it
// stopped, and the data tables replaced indexes left behind are cleared. Each chunk is its own transaction, so a run cut short loses
// nothing and the next run resumes; the chunks go back to back while no other holder of the file is there and slow down while one is.
// The work must then be settled, since another process may change the indexes meanwhile. With vacuum set, the file is compacted last,
// unless another holder is there or another connection writes, and a compaction that fails leaves the rebuilt index as it is. progress
// hears a line between the transactions, and every vacuumTick while the vacuum runs
func (s *store) optimizeSearch(ctx context.Context, vacuum bool, progress sessions.Progress) error {
	path, err := s.openPath(ctx)
	if err != nil {
		return err
	}
	// One process rebuilds at a time: a server rebuilding detached indexes in the background takes the same lock
	release, admitted := admission(ctx, path, rebuildWait)
	if !admitted {
		return errors.New("Another icebath is rebuilding the search index right now. Run this again once it finishes.")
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
			progress("  Continuing the rebuild that was cut short...", sessions.ToneSaid)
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
		return fmt.Errorf("The search index could not be rebuilt: %s\nNo data was lost. Rebuild it again to continue.", strs.Sentence(err.Error()))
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
		return fmt.Errorf("The search index rebuild did not finish, because another process changed the index meanwhile and %s. No data "+
			"was lost. Rebuild it again to finish.", reason)
	}
	if !vacuum {
		return nil
	}
	// A vacuum holds the write lock for minutes on a large store, so a live writer would time out in the middle of a write
	if len(s.vacuumBlockers(path)) > 0 || s.writerElsewhere(ctx) {
		log.Info().Str("path", path).Msg("Skipped the VACUUM after the search index rebuild, because another process is using the database")
		progress("  The database was not compacted, because another process is using it. Use Free space in /storage once it is closed to "+
			"give the freed space back to the disk.", sessions.ToneWarn)
		return nil
	}
	stop := s.vacuumTicks(ctx, progress)
	_, err = s.vacuum(ctx)
	stop()
	if err != nil {
		log.Warn().Err(err).Msg("The VACUUM after the search index rebuild failed")
		progress("  The database could not be compacted: "+strs.Sentence(err.Error())+" The search index is rebuilt. Use Free space in "+
			"/storage later to give the freed space back to the disk.", sessions.ToneWarn)
	}
	return nil
}

// slowed adds to a progress line that the work goes slower while another process uses the database, when it does
func slowed(line string, slow bool) string {
	if !slow {
		return line
	}
	return strings.TrimSuffix(line, ".") + ", going slower while another process uses the database."
}

// trashLine tells how far the clearing of the trash tables got: the table among the tables of the run, and its rows cleared
func trashLine(at trashProgress) string {
	percent := int64(100)
	if at.total > 0 {
		percent = min(100, at.cleared*100/at.total)
	}
	return fmt.Sprintf("  Clearing the replaced search index: table %d of %d, %d%% done, %s of %s rows.", at.place, at.tables, percent,
		strs.Number(float64(min(at.cleared, at.total))), strs.Number(float64(at.total)))
}

// vacuumTicks tells progress at once, and then every vacuumTick until the returned stop runs, how long the vacuum has run, from the size
// of the file to about the size of its live pages when the pages can be read. stop waits for the last line, so progress is never told
// two lines at once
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
		text := fmt.Sprintf("  Compacting the database: %dm %02ds so far", int(elapsed.Minutes()), int(elapsed.Seconds())%60)
		if known {
			text += fmt.Sprintf(", from %s to about %s", bytesOf(pages*pageSize), bytesOf((pages-free)*pageSize))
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

func (s *store) cleanMarkers(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	// A dry run tells only what it would clear
	if !r.GetDryRun() {
		progress("Looking for replies saved as a bare tool marker...", sessions.ToneSaid)
	}
	// The request's profile limits the replies to that profile's sessions. An empty profile covers every profile
	of, args := "", []any{}
	if profile := r.GetProfile(); profile != "" {
		of, args = " AND session_id IN (SELECT id FROM sessions WHERE profile = ?)", []any{profile}
	}
	// find returns the id and session id for every reply that is a bare marker, and the distinct sessions with such replies
	find := func(q querier) ([]int64, []string, []string, error) {
		rows, err := q.QueryContext(ctx, `SELECT id, session_id, COALESCE(content, '') FROM messages WHERE role = 'assistant' AND tool_calls IS NOT `+
			`NULL AND tool_calls <> ''`+of, args...)
		if err != nil {
			return nil, nil, nil, err
		}
		defer rows.Close()
		var ids []int64
		var in, held []string
		for rows.Next() {
			var id int64
			var session, content string
			if err := rows.Scan(&id, &session, &content); err != nil {
				return nil, nil, nil, err
			}
			if staleMarker.MatchString(strings.TrimSpace(content)) {
				ids = append(ids, id)
				in = append(in, session)
				if !slices.Contains(held, session) {
					held = append(held, session)
				}
			}
		}
		return ids, in, held, rows.Err()
	}
	// The backup copy is written through the writer, since the readers of a database with a rollback journal refuse every change
	db, done, err := s.writing(ctx)
	if err != nil {
		return err
	}
	ids, _, held, err := find(db)
	if err == nil && len(ids) > 0 && !r.GetDryRun() && r.GetBackup() {
		backup := fmt.Sprintf("%s.pre-clean-markers-backup-%s", s.path, time.Now().Format("20060102_150405"))
		if _, err = db.ExecContext(ctx, `VACUUM INTO ?`, backup); err == nil {
			progress("  Backed up the database to "+backup+".", sessions.ToneSaid)
		}
	}
	done()
	if err != nil {
		return translate(s.path, err)
	}
	if len(ids) == 0 {
		return &sessions.Unneeded{Text: "No reply is saved as a bare tool marker, so there is nothing to clear."}
	}
	if r.GetDryRun() {
		progress("Would clear the text of "+strs.Count(len(ids), "reply")+" in "+strs.Count(len(held), "session")+".", sessions.ToneSaid)
		return nil
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		found, in, _, err := find(tx)
		if err != nil {
			return err
		}
		// Only the live process that runs a session writes the session transcript, so the replies in that session stay for that process.
		// The check for each session runs here, in the transaction that clears its replies
		ids, held = nil, nil
		left := map[string]bool{}
		for i, id := range found {
			session := in[i]
			spared, checked := left[session]
			if !checked {
				err := s.check(ctx, tx, session, false)
				if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
					spared = true
				} else if err != nil {
					return err
				}
				left[session] = spared
			}
			if spared {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET content = '' WHERE id = ?`, id); err != nil {
				return err
			}
			ids = append(ids, id)
			if !slices.Contains(held, session) {
				held = append(held, session)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(held) == 0 {
		return &sessions.Unneeded{Text: "No reply was cleared. The sessions with these replies are running in another terminal."}
	}
	s.changed(held...)
	progress("Cleared the text of "+strs.Count(len(ids), "reply")+" in "+strs.Count(len(held), "session")+".", sessions.ToneGood)
	return nil
}

// orphans gives each chat app session of the profile that lost its chat identity the identity of the keyed session it continued, as
// upstream's routing repair does. A dry run only lists the sessions and what the repair would do
func (s *store) orphans(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	repair := routing{s}
	// A request without a window reads the default one, and a window it sets is used as it is, as upstream's repair takes max_gap_s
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
			progress(named+" can't be repaired: "+orphan.Reason+".", sessions.ToneWarn)
			continue
		}
		progress(named+" takes the chat key "+orphan.Key+" of "+orphan.Donor+", found by "+orphan.Evidence+".", sessions.ToneSaid)
		adoptable = append(adoptable, orphan)
	}
	if len(adoptable) == 0 {
		return &sessions.Unneeded{Text: strs.Count(len(found), "session") + " lost the chat identity, and none can be repaired for sure."}
	}
	if r.GetDryRun() {
		progress(fmt.Sprintf("%d of %s can be repaired. Run the repair without a dry run to repair them.", len(adoptable),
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
			progress(orphan.ID+" was not repaired, because it or "+orphan.Donor+" changed since the check.", sessions.ToneWarn)
			continue
		}
		repaired++
		progress(orphan.ID+" now has the chat key "+orphan.Key+".", sessions.ToneGood)
	}
	tone := sessions.ToneGood
	if repaired < len(adoptable) {
		tone = sessions.ToneWarn
	}
	progress(fmt.Sprintf("Repaired %d of %s.", repaired, strs.Count(len(adoptable), "session")), tone)
	return nil
}

// target returns the file a task works on: the path in the request, otherwise the database file in the settings
func (s *store) target(r *sessionsv1.MaintainRequest) (string, error) {
	path := fsx.ExpandHome(strings.TrimSpace(r.GetPath()))
	switch {
	case path == "":
		return s.file()
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("%s is not a full path. Give the database path starting with / or ~.", path)
	}
	return filepath.Clean(path), nil
}

// task pairs a maintenance task in a request with the method that runs it
type task struct {
	kind sessionsv1.Task
	run  func(*store, context.Context, *sessionsv1.MaintainRequest, sessions.Progress) error
}

// tasks lists every maintenance task that Maintain runs. Each task takes one line
func tasks() []task {
	return []task{
		{sessionsv1.Task_TASK_OPTIMIZE, (*store).optimize},
		{sessionsv1.Task_TASK_OPTIMIZE_STORAGE, (*store).optimizeStorage},
		{sessionsv1.Task_TASK_CLEAN_MARKERS, (*store).cleanMarkers},
		{sessionsv1.Task_TASK_REPAIR, (*store).repair},
		{sessionsv1.Task_TASK_RECOVER, (*store).recover},
		{sessionsv1.Task_TASK_JOURNAL_MODE, (*store).journalMode},
		{sessionsv1.Task_TASK_ORPHANS, (*store).orphans},
		{sessionsv1.Task_TASK_RETITLE_SKILLS, (*store).retitleSkills},
		{sessionsv1.Task_TASK_DELETE_EMPTY, (*store).deleteEmpty},
	}
}
