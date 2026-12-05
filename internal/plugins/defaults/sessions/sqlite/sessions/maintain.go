package sessions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Assistant reply text that is only a bracketed tool name, left by a tool-call template of older local models
var staleMarker = regexp.MustCompile(`^\[[A-Za-z_][A-Za-z0-9_.-]*\]$`)

// Failed repairs of one damaged file after which repair stops trying it
const repairBudget = 3

func (s *store) Maintain(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	switch r.GetTask() {
	case sessionsv1.Task_TASK_OPTIMIZE:
		return s.optimize(ctx, r, progress)
	case sessionsv1.Task_TASK_OPTIMIZE_STORAGE:
		return s.optimizeStorage(ctx, r, progress)
	case sessionsv1.Task_TASK_CLEAN_MARKERS:
		return s.cleanMarkers(ctx, r, progress)
	case sessionsv1.Task_TASK_REPAIR:
		return s.repair(ctx, r, progress)
	case sessionsv1.Task_TASK_RECOVER:
		return s.recover(ctx, r, progress)
	case sessionsv1.Task_TASK_JOURNAL_MODE:
		return s.journalMode(ctx, r, progress)
	}
	return errors.New("Unknown maintenance task.")
}

// Count of bytes in words
func bytesOf(n int64) string {
	return strs.Size(float64(n))
}

// What a repair strategy did, in words
func how(strategy string) string {
	switch strategy {
	case "reconcile_schema":
		return "It added the tables and columns the database lacked, and made its indexes, triggers and views as this version of icebath " +
			"makes them."
	case "rebuild_fts":
		return "It rebuilt the search index."
	case "reindex_btree":
		return "It rebuilt the indexes of the database."
	case "dedup_schema":
		return "It removed doubled entries from the layout of the database."
	case "drop_fts_rebuild":
		return "It dropped the search index and built it again."
	case "repaired_by_other_process":
		return "Another icebath repaired it first."
	case "already_healthy":
		return "It was in good shape already."
	}
	return "It used the repair " + strategy + "."
}

func size(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func (s *store) optimize(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	if refused := refusal("Freeing space", s.path, foreignHolders(s.path), r.GetForce()); refused != "" {
		return &sessions.HeldError{Text: refused}
	}
	before := size(s.path)
	progress("Tidying the search index and compacting the session database...", sessions.ToneSaid)
	db, done, err := s.read(ctx)
	if err != nil {
		return err
	}
	merged := s.optimizeIndexes(ctx, db)
	done()
	if err := s.vacuum(ctx); err != nil {
		return fmt.Errorf("The session database could not be compacted: %s", strs.Sentence(err.Error()))
	}
	after := size(s.path)
	if db, done, err := s.read(ctx); err == nil {
		var pages, pageSize int64
		if db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages) == nil && db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize) == nil {
			after = pages * pageSize
		}
		done()
	}
	progress("Tidied "+strs.Count(merged, "search index")+".", sessions.ToneGood)
	change := "which freed " + bytesOf(before-after)
	if after > before {
		change = "which grew it by " + bytesOf(after-before)
	}
	progress(fmt.Sprintf("The database went from %s to %s, %s.", bytesOf(before), bytesOf(after), change), sessions.ToneSaid)
	return nil
}

// Why the search indexes need a rebuild, empty when they are in step
func (s *store) indexDrift(ctx context.Context, db *sql.DB) (string, error) {
	if _, stale, err := meta(ctx, db, "fts_stale"); err != nil || stale {
		return "the search index was set aside after damage", err
	}
	if _, _, running, err := progressOf(ctx, db, wordBackfill); err != nil || running {
		return "an earlier rebuild was interrupted", err
	}
	if _, _, running, err := progressOf(ctx, db, trigramBackfill); err != nil || running {
		return "an earlier rebuild of the search index for East Asian text was interrupted", err
	}
	if _, _, running, err := progressOf(ctx, db, bigramBackfill); err != nil || running {
		return "an earlier rebuild of the search index for East Asian words was interrupted", err
	}
	var messages, indexed int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&messages); err != nil {
		return "", err
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages_fts_docsize`).Scan(&indexed); err != nil {
		return "the search index is missing", nil
	}
	if messages > 0 && indexed == 0 {
		return "the search index is empty while messages are saved", nil
	}
	if s.config.GetBool(sqliteconfig.CJKFTS) {
		var trigram int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages_fts_trigram_docsize`).Scan(&trigram); err != nil {
			return "the search index for East Asian text is missing", nil
		}
		var bigram int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages_fts_cjk_docsize`).Scan(&bigram); err != nil {
			return "the search index for East Asian words is missing", nil
		}
	}
	return "", nil
}

// Free bytes of the file system the path is on
func freeSpace(path string) (int64, bool) {
	free, _, ok := fsx.Disk(path)
	return free, ok
}

func (s *store) optimizeStorage(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	db, done, err := s.read(ctx)
	if err != nil {
		return err
	}
	drift, err := s.indexDrift(ctx, db)
	done()
	if err != nil {
		return err
	}
	if drift == "" {
		return &sessions.Unneeded{Text: "The search index is in good shape, so there is nothing to do."}
	}
	if refused := refusal("Rebuilding the search index", s.path, foreignHolders(s.path), r.GetForce()); refused != "" {
		return &sessions.HeldError{Text: refused}
	}
	current := size(s.path)
	need := current
	label := ", compacting included"
	if r.GetNoVacuum() {
		need, label = current*3/10, ""
	}
	if r.GetDryRun() {
		progress("The search index of "+s.path+" needs a rebuild, because "+drift+".", sessions.ToneSaid)
		progress("  The database takes "+bytesOf(current)+" now.", sessions.ToneSaid)
		if free, ok := freeSpace(filepath.Dir(s.path)); ok {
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
	// One process rebuilds at a time: a server mending the index in the background holds the same lock
	err = sqlitex.Locked(s.path+".fts_rebuild.lock", 5*time.Second, func(locked bool) error {
		if !locked {
			return errors.New("Another icebath is rebuilding the search index right now. Run this again once it finishes.")
		}
		stale, running, err := s.needs(ctx)
		if err != nil {
			return err
		}
		// A rebuild left unfinished goes on from where it stopped. Anything else starts over
		if stale || !running {
			progress("  Rebuilding the search index...", sessions.ToneSaid)
			if err := s.reindex(ctx); err != nil {
				return err
			}
		} else {
			progress("  Going on with the rebuild that was cut short...", sessions.ToneSaid)
		}
		last := time.Time{}
		return s.fill(ctx, false, func(label string, indexed, total int64) {
			if time.Since(last) >= time.Second || indexed >= total {
				last = time.Now()
				progress(filled(label, indexed, total), sessions.ToneSaid)
			}
		})
	})
	if err != nil {
		return fmt.Errorf("The search index could not be rebuilt: %s\nNo data was lost. Rebuild it again to go on.", strs.Sentence(err.Error()))
	}
	if !r.GetNoVacuum() {
		started := time.Now()
		progress(fmt.Sprintf("  Compacting the database, from %s to about %s...", bytesOf(current), bytesOf(current*7/10)), sessions.ToneSaid)
		if err := s.vacuum(ctx); err != nil {
			return fmt.Errorf("The database could not be compacted: %s\nNo data was lost. Rebuild it again to go on.", strs.Sentence(err.Error()))
		}
		progress(fmt.Sprintf("  Compacted the database to %s in %s.", bytesOf(size(s.path)), strs.About(time.Since(started))), sessions.ToneSaid)
	}
	progress("Rebuilt the search index.", sessions.ToneGood)
	progress(fmt.Sprintf("  The database went from %s to %s.", bytesOf(current), bytesOf(size(s.path))), sessions.ToneSaid)
	if r.GetNoVacuum() {
		progress("  The database was not compacted. Use Free space in /storage later to give the freed space back to the disk.", sessions.ToneSaid)
	}
	return nil
}

func (s *store) cleanMarkers(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	// A dry run tells only what it would clear
	if !r.GetDryRun() {
		progress("Looking for replies saved as a bare tool marker...", sessions.ToneSaid)
	}
	// Replies of the sessions of the profile the request names, of every profile for none
	of, args := "", []any{}
	if profile := r.GetProfile(); profile != "" {
		of, args = " AND session_id IN (SELECT id FROM sessions WHERE profile = ?)", []any{profile}
	}
	// The replies that are a bare marker, the session of each, and the sessions they are in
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
	db, done, err := s.read(ctx)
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
		return err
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
		// The replies of a session another live process runs are left to that process, which alone writes its transcript. Each session is
		// checked here, in the transaction that clears its replies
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
		return &sessions.Unneeded{Text: "Nothing was cleared. The sessions with these replies are running in another terminal."}
	}
	s.changed(held...)
	progress("Cleared the text of "+strs.Count(len(ids), "reply")+" in "+strs.Count(len(held), "session")+".", sessions.ToneGood)
	return nil
}

// Whether the file opens and works cleanly, and why not: its integrity, its tables, its search indexes read and written
func probe(ctx context.Context, path string) (bool, string) {
	db, err := sql.Open("sqlite", "file:"+path+"?"+url.Values{"_pragma": {"busy_timeout(5000)"}, "_txlock": {"immediate"}}.Encode())
	if err != nil {
		return false, err.Error()
	}
	defer db.Close()
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return false, err.Error()
	}
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return false, err.Error()
	}
	problems, err := collect(rows)
	if err != nil {
		return false, err.Error()
	}
	if len(problems) != 1 || problems[0] != "ok" {
		return false, strings.Join(problems[:min(3, len(problems))], ", ")
	}
	var count int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&count); err != nil {
		return false, err.Error()
	}
	for _, table := range []string{"messages_fts", "messages_fts_trigram", "messages_fts_cjk"} {
		var one int
		err := db.QueryRowContext(ctx, `SELECT 1 FROM `+table+` WHERE `+table+` MATCH '""' LIMIT 1`).Scan(&one)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no such table") && !strings.Contains(err.Error(), "no such column") {
			return false, fmt.Sprintf("reading the search index %s failed: %v", table, err)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, "writing to the search index failed: " + err.Error()
	}
	defer tx.Rollback()
	id := fmt.Sprintf("_icebath_fts_health_probe_%d", time.Now().UnixNano())
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, started_at) VALUES (?, '', '_health_probe', ?)`, id, now()); err != nil {
		return false, "writing to the search index failed: " + err.Error()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', '_fts_health_probe', ?, ?)`,
		id, now(), id); err != nil {
		return false, "writing to the search index failed: " + err.Error()
	}
	return true, ""
}

// What bringing the file into the layout of this version takes, read without changing it: a *sqlitex.Mismatch when it is of another layout
func inspect(ctx context.Context, path string) (sqlitex.Plan, error) {
	want, err := declare(ctx)
	if err != nil {
		return sqlitex.Plan{}, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return sqlitex.Plan{}, err
	}
	defer db.Close()
	return sqlitex.Inspect(ctx, db, want)
}

// What a plan changes, in words. Empty when it changes nothing
func changes(plan sqlitex.Plan) string {
	var why []string
	for _, table := range plan.Missing {
		why = append(why, "the table "+table+" is missing")
	}
	for _, column := range plan.Added {
		table, name, _ := strings.Cut(column, ".")
		why = append(why, "the column "+name+" of the table "+table+" is missing")
	}
	for _, o := range plan.Dropped {
		kind := o.Type
		if kind == sqlitex.Virtual {
			kind = "virtual table"
		}
		why = append(why, "the "+kind+" "+o.Name+" is not as this version of icebath makes it")
	}
	return strings.Join(why, ", ")
}

// File a task works on: the one the request names, otherwise the database the settings name
func (s *store) target(r *sessionsv1.MaintainRequest) (string, error) {
	path := fsx.ExpandHome(strings.TrimSpace(r.GetPath()))
	switch {
	case path == "":
		return s.file()
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("%s is no whole path. Name the database starting with / or ~.", path)
	}
	return filepath.Clean(path), nil
}

func (s *store) repair(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	path, err := s.target(r)
	if err != nil {
		return err
	}
	// A repair reads and rebuilds the store through connections of its own, which need the store's functions
	if err := registerFunctions(); err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return &sessions.Unneeded{Text: "There is no session database at " + path + ", so there is nothing to repair."}
	}
	checkOnly := path + " does not open cleanly. Use Repair in /storage to mend it."
	// A file of another layout is no damage to mend: it is set aside whole and a new database started, as opening it does
	plan, layout := inspect(ctx, path)
	if mismatch, other := errors.AsType[*sqlitex.Mismatch](layout); other {
		progress(path+" does not open, because it was made by another version of icebath: "+strings.Join(mismatch.Reasons, ", ")+".", sessions.ToneBad)
		if r.GetCheckOnly() {
			return errors.New(checkOnly)
		}
		return s.setAside(ctx, path, progress)
	}
	healthy, reason := probe(ctx, path)
	if healthy {
		if layout != nil {
			return fmt.Errorf("icebath could not check the layout of the session database: %s", strs.Sentence(layout.Error()))
		}
		why := changes(plan)
		if why == "" {
			return &sessions.Unneeded{Text: path + " opens cleanly, so it does not need a repair."}
		}
		progress(path+" does not open cleanly, because "+why+".", sessions.ToneBad)
		if r.GetCheckOnly() {
			return errors.New(checkOnly)
		}
		return s.relayout(ctx, path, r.GetBackup(), progress)
	}
	progress(path+" does not open cleanly: "+strs.Sentence(reason), sessions.ToneBad)
	if r.GetCheckOnly() {
		return errors.New(checkOnly)
	}
	// The repaired copy takes the file's place, which would lose what another process holding it has yet to write back
	if err := exclusive("Repairing", path, r.GetForce()); err != nil {
		return err
	}
	if r.GetBackup() {
		progress("Repairing it, after making a backup...", sessions.ToneSaid)
	} else {
		progress("Repairing it...", sessions.ToneSaid)
	}
	var backup, strategy string
	operate := func() error {
		var err error
		backup, strategy, err = s.surgery(ctx, path, r.GetBackup())
		return err
	}
	// The file in use is repaired with it closed and no read or write of this process in flight
	if s.inUse(path) {
		err = s.exclusively(operate)
	} else {
		err = operate()
	}
	if backup != "" {
		progress("  Backed up the database to "+backup+".", sessions.ToneSaid)
	}
	if err != nil {
		lines := []string{"The repair failed: " + strs.Sentence(err.Error())}
		source := path
		if backup != "" {
			lines = append(lines, "  The backup is kept at "+backup+".")
			source = backup
		}
		lines = append(lines, "  Keep both the database and the backup, and do not delete them.", "",
			"  Next, use Rescue in /storage on "+source+".",
			"  It first shows what can be rescued, changing nothing, then writes what it can into a new database,",
			"  leaving the one in use as it is.")
		return errors.New(strings.Join(lines, "\n"))
	}
	progress("  "+how(strategy), sessions.ToneSaid)
	progress(s.recovered(ctx, path), sessions.ToneGood)
	return nil
}

func (s *store) recovered(ctx context.Context, path string) string {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return "Repaired the database."
	}
	defer db.Close()
	var count int64
	if db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&count) != nil {
		return "Repaired the database."
	}
	return "Repaired the database, which holds " + strs.Count(int(count), "session") + "."
}

// Brings a database that opens cleanly into the layout of this version in place, under the lock of its first open, after a backup when
// asked for
func (s *store) relayout(ctx context.Context, path string, backup bool, progress sessions.Progress) error {
	progress("Repairing it...", sessions.ToneSaid)
	err := s.reopen(ctx, path, func() error {
		if !backup {
			return nil
		}
		kept := fmt.Sprintf("%s.pre-repair-backup-%s", path, time.Now().Format("20060102_150405"))
		db, err := sql.Open("sqlite", "file:"+path+"?"+url.Values{"_pragma": {"busy_timeout(5000)"}}.Encode())
		if err != nil {
			return err
		}
		defer db.Close()
		// A copy SQLite writes from one read holds the database as it was at one moment, writes of other processes aside
		if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, kept); err != nil {
			return fmt.Errorf("the backup could not be made, so the repair stopped rather than change the only copy of the database: %w", err)
		}
		progress("  Backed up the database to "+kept+".", sessions.ToneSaid)
		return nil
	})
	if err != nil {
		return fmt.Errorf("The repair failed: %s", strs.Sentence(err.Error()))
	}
	progress("  "+how("reconcile_schema"), sessions.ToneSaid)
	progress(s.recovered(ctx, path), sessions.ToneGood)
	return nil
}

// Moves a database of another layout aside, under the lock of its first open, and starts a new one in its place
func (s *store) setAside(ctx context.Context, path string, progress sessions.Progress) error {
	err := s.reopen(ctx, path, func() error {
		backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
		if err != nil {
			return fmt.Errorf("the database could not be moved aside: %w", err)
		}
		progress("  Moved the database to "+backup+". To see which sessions can be brought back, use Rescue in /storage on it.", sessions.ToneSaid)
		return nil
	})
	if err != nil {
		return fmt.Errorf("The repair failed: %s", strs.Sentence(err.Error()))
	}
	progress("Started a new session database at "+path+".", sessions.ToneGood)
	return nil
}

// Opens the file at the path again under the lock of its first open, after the function readies it, the store letting go of it first
// when it is the one in use. The store opens it again when it is next asked for
func (s *store) reopen(ctx context.Context, path string, before func() error) error {
	if s.inUse(path) {
		return s.exclusively(func() error { return s.firstOpen(ctx, path, before) })
	}
	return s.firstOpen(ctx, path, before)
}

// Readies the file with the function and opens it with a store of its own, under the lock of its first open
func (s *store) firstOpen(ctx context.Context, path string, before func() error) error {
	return sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		if !locked {
			return errors.New("another icebath is opening the session database right now. Run the repair again in a moment")
		}
		if err := before(); err != nil {
			return err
		}
		// A store of its own opens it, so the one in use keeps its state for its own file
		db, err := (&store{config: s.config, registry: s.registry}).connect(ctx, path)
		if err != nil {
			return err
		}
		return db.Close()
	})
}

// Failed repairs of the file as it is now, by a fingerprint of its head and tail
type attempts struct {
	Fingerprint string `json:"fingerprint"`
	Failed      int    `json:"failed_attempts"`
	Last        string `json:"last_attempt"`
}

func fingerprint(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	hash := sha256.New()
	head := make([]byte, 64<<10)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	for _, span := range [][2]int{{24, 28}, {92, 96}} {
		for i := span[0]; i < span[1] && i < len(head); i++ {
			head[i] = 0
		}
	}
	hash.Write(head)
	if info.Size() > 64<<10 {
		tail := make([]byte, 64<<10)
		if n, err := f.ReadAt(tail, max(info.Size()-64<<10, 0)); err == nil || n > 0 {
			hash.Write(tail[:n])
		}
	}
	return fmt.Sprintf("%d:%s", info.Size(), hex.EncodeToString(hash.Sum(nil))[:32])
}

// Repairs a damaged file: a backup first, then each strategy on a scratch copy until one leaves it working, which then takes the file's place
func (s *store) surgery(ctx context.Context, path string, keepBackup bool) (string, string, error) {
	ledger := path + ".repair-attempts.json"
	print := fingerprint(path)
	var record attempts
	if data, err := os.ReadFile(ledger); err == nil && json.Unmarshal(data, &record) == nil && record.Fingerprint == print && record.Failed >= repairBudget {
		return "", "", fmt.Errorf("the automatic repair already failed %s on this file, so the damage is deeper than it can mend.\n"+
			"  Bring back a backup, or rescue what you can from %s with Rescue in /storage.\n"+
			"  To try the automatic repair again anyway, delete %s.", strs.Count(record.Failed, "time"), path, filepath.Base(ledger))
	}
	var backup, strategy string
	err := sqlitex.Locked(path+".repair.lock", 120*time.Second, func(locked bool) error {
		if !locked {
			if healthy, _ := probe(ctx, path); healthy {
				strategy = "repaired_by_other_process"
				return nil
			}
			return errors.New("another icebath is repairing the session database right now, so this repair stopped. Run it again once the other " +
				"finishes")
		}
		if healthy, _ := probe(ctx, path); healthy {
			strategy = "already_healthy"
			return nil
		}
		if keepBackup {
			var err error
			if backup, err = copyBundle(path, fmt.Sprintf("%s.malformed-backup-%s", path, time.Now().Format("20060102_150405"))); err != nil {
				return fmt.Errorf("the backup could not be made, so the repair stopped rather than change the only copy of the database: %w", err)
			}
		}
		scratch := path + ".repair-scratch"
		removeBundle(scratch)
		defer removeBundle(scratch)
		if _, err := copyBundle(path, scratch); err != nil {
			return fmt.Errorf("a working copy of %s could not be made: %w", path, err)
		}
		var failure error
		for _, attempt := range []struct {
			name string
			run  func(db *sql.DB) error
		}{
			{"rebuild_fts", func(db *sql.DB) error {
				for _, table := range []string{"messages_fts", "messages_fts_trigram", "messages_fts_cjk"} {
					if _, err := db.ExecContext(ctx, `INSERT INTO `+table+`(`+table+`) VALUES ('rebuild')`); err != nil && !strings.Contains(err.Error(), "no such table") {
						return err
					}
				}
				return nil
			}},
			{"reindex_btree", func(db *sql.DB) error { _, err := db.ExecContext(ctx, "REINDEX"); return err }},
			{"dedup_schema", func(db *sql.DB) error {
				if _, err := db.ExecContext(ctx, "PRAGMA writable_schema=ON"); err != nil {
					return err
				}
				if _, err := db.ExecContext(ctx, `DELETE FROM sqlite_master WHERE rowid NOT IN (SELECT MIN(rowid) FROM sqlite_master GROUP BY type, name)`); err != nil {
					return err
				}
				var version int64
				if err := db.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version); err != nil {
					return err
				}
				_, err := db.ExecContext(ctx, fmt.Sprintf("PRAGMA schema_version=%d", (version+1)%(1<<31)))
				return err
			}},
			{"drop_fts_rebuild", func(db *sql.DB) error {
				if _, err := db.ExecContext(ctx, "PRAGMA writable_schema=ON"); err != nil {
					return err
				}
				if _, err := db.ExecContext(ctx, `DELETE FROM sqlite_master WHERE name LIKE 'messages_fts%'`); err != nil {
					return err
				}
				_, err := db.ExecContext(ctx, "VACUUM")
				return err
			}},
		} {
			db, err := sql.Open("sqlite", "file:"+scratch)
			if err != nil {
				return err
			}
			err = attempt.run(db)
			db.Close()
			if err == nil {
				if healthy, why := probe(ctx, scratch); healthy {
					strategy = attempt.name
					break
				} else {
					err = errors.New(why)
				}
			}
			failure = err
		}
		if strategy == "" {
			return failure
		}
		for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
			os.Remove(path + sidecar)
		}
		if err := os.Rename(scratch, path); err != nil {
			return fmt.Errorf("the repaired copy could not replace the database: %w", err)
		}
		return nil
	})
	if err != nil {
		// Failures of the file as it is now count on from those before, and a file changed since starts its count again
		failed := 1
		if record.Fingerprint == print {
			failed = record.Failed + 1
		}
		record = attempts{Fingerprint: print, Failed: failed, Last: time.Now().Format("2006-01-02T15:04:05")}
		if data, jsonErr := json.Marshal(record); jsonErr == nil {
			fsx.Write(ledger, data, 0o600)
		}
		return backup, "", err
	}
	os.Remove(ledger)
	return backup, strategy, nil
}

// Copies the database and its journals to the target, the main file last. Returns the target
func copyBundle(source, target string) (string, error) {
	for _, sidecar := range []string{"-wal", "-shm", "-journal", ""} {
		in, err := os.Open(source + sidecar)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		out, err := os.OpenFile(target+sidecar, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			in.Close()
			return "", err
		}
		_, err = io.Copy(out, in)
		in.Close()
		if syncErr := out.Sync(); err == nil {
			err = syncErr
		}
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return "", err
		}
	}
	return target, nil
}

func removeBundle(path string) {
	for _, sidecar := range []string{"", "-wal", "-shm", "-journal"} {
		os.Remove(path + sidecar)
	}
}

func (s *store) journalMode(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	path, err := s.target(r)
	if err != nil {
		return err
	}
	target := strings.ToLower(r.GetMode())
	if target != sqliteconfig.WAL && target != sqliteconfig.Delete {
		return errors.New("The journal mode must be delete or wal.")
	}
	// The file in use is switched with it closed and no read or write of this process in flight
	if s.inUse(path) {
		return s.exclusively(func() error { return s.switchMode(ctx, r, path, target, progress) })
	}
	return s.switchMode(ctx, r, path, target, progress)
}

// Switches the journal mode of the file at the path to the target
func (s *store) switchMode(ctx context.Context, r *sessionsv1.MaintainRequest, path, target string, progress sessions.Progress) error {
	current := headerMode(path)
	if current == target {
		return &sessions.Unneeded{Text: fmt.Sprintf("The journal mode for %s is already %s.", path, target)}
	}
	if target == sqliteconfig.WAL && crossVM(filepath.Dir(path)) {
		return fmt.Errorf("The journal mode for %s was not changed, because the file is on a file system shared with a virtual machine, virtiofs "+
			"or 9p, where wal damages data without warning.", path)
	}
	// A switch under a process that holds the file loses what that process has yet to write back, so forcing it goes only past holders the
	// scan could not inspect, once every other icebath was quit by hand
	if err := exclusive("Switching the journal mode", path, r.GetForce()); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?"+url.Values{"_pragma": {"busy_timeout(0)"}}.Encode())
	if err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return err
	}
	_, err = setMode(ctx, conn, strings.ToUpper(target))
	conn.Close()
	db.Close()
	if err != nil {
		return err
	}
	after := headerMode(path)
	if after != target {
		return fmt.Errorf("The journal mode for %s is still %s after the switch.", path, after)
	}
	progress(fmt.Sprintf("The journal mode for %s changed from %s to %s, and the file confirms it.", path, current, target), sessions.ToneGood)
	if s.inUse(path) && s.config.GetString(sqliteconfig.JournalMode) != target {
		progress(fmt.Sprintf("  Journal mode in /settings under Session storage › SQLite is %s, so icebath switches the file back the next time it "+
			"opens it. Set it to %s to keep this.", s.writtenText(sqliteconfig.JournalMode), target), sessions.ToneWarn)
	}
	return nil
}

// Journal mode the file's header records, read without SQLite
func headerMode(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "none, because the file is missing"
	}
	defer f.Close()
	header := make([]byte, 20)
	if n, _ := io.ReadFull(f, header); n < 20 || string(header[:16]) != "SQLite format 3\x00" {
		return "none, because the file is not a database"
	}
	switch {
	case header[18] == 1 && header[19] == 1:
		return sqliteconfig.Delete
	case header[18] == 2 && header[19] == 2:
		return sqliteconfig.WAL
	}
	return fmt.Sprintf("unknown, with the marks %d and %d", header[18], header[19])
}
