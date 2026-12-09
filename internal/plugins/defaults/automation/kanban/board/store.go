package board

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One board's file, open for the life of icebath, written one transaction at a time
type Store struct {
	// Boards it is one of, through which it reaches the settings and the hosts
	boards *Boards
	slug   string
	folder string
	// Connections to the file, made again when another program replaced or removed the file they were made to
	db atomic.Pointer[sql.DB]
	// The file as it was when opened, read holding the lock of the boards
	file os.FileInfo
	// The file keeps a write-ahead log, as it was found when opened
	wal atomic.Bool
	// Held while a log of a task is written or the time of the last pass of the write-ahead log is read or set
	mu sync.Mutex
	// When the write-ahead log was last passed into the file
	checkpointed time.Time
}

// Slug of the board
func (s *Store) Slug() string {
	return s.slug
}

// Folder of the board
func (s *Store) Folder() string {
	return s.folder
}

// One write transaction: the store, the time it began, and what runs once it committed
type tx struct {
	*sql.Tx
	store *Store
	now   time.Time
	after []func()
}

// Error of a run that is not on the board
var errNoRun = errors.New("There is no such run on the board. /kanban runs lists a task's runs.")

// Runs the change in one IMMEDIATE transaction, tried again while another writer holds the lock up to the lock wait, then what it left
// for after the commit, in order
func (s *Store) write(ctx context.Context, change func(t *tx) error) error {
	wait := s.boards.config.GetDuration(kanbanconfig.BusyTimeout)
	start := time.Now()
	for {
		t := &tx{store: s, now: time.Now()}
		err := func() error {
			begun, err := s.db.Load().BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer begun.Rollback()
			t.Tx = begun
			if err := change(t); err != nil {
				return err
			}
			return begun.Commit()
		}()
		if err == nil {
			if s.torn(ctx) {
				log.Error().Str("board", s.slug).Str("folder", s.folder).
					Msg("After a write, a board's file is shorter than its header's page count because the disk did not store all of it")
				return fmt.Errorf("The board %s lost the end of its file while saving the change because the disk did not store all of it. "+
					"/kanban --board %s repair checks the board.", s.slug, s.slug)
			}
			for _, work := range t.after {
				work()
			}
			s.boards.stir()
			return nil
		}
		if !contended(err) {
			return plainly(s.slug, filepath.Join(s.folder, "kanban.db"), err)
		}
		if time.Since(start) >= wait {
			log.Warn().Str("board", s.slug).Dur("wait", wait).Msg("A board stayed locked by another writer for the whole lock wait")
			return fmt.Errorf("The board %s is busy with another writer. Try again in a moment.", s.slug)
		}
		if err := s.pause(ctx); err != nil {
			return err
		}
	}
}

// Waits 20 to 150 ms before a write tries again, less when the context ends first
func (s *Store) pause(ctx context.Context) error {
	timer := time.NewTimer(time.Duration(20+mathrand.IntN(131)) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Whether SQLite answered that another connection holds the lock the statement needs
func contended(err error) bool {
	var problem *sqlite.Error
	if errors.As(err, &problem) {
		code := problem.Code() & 0xff
		return code == 5 || code == 6
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "database is locked") || strings.Contains(text, "database is busy")
}

// Failure of SQLite on the file of a board said so a user can act on it, by what SQLite reported. Any other failure as it is
func plainly(slug, path string, err error) error {
	var problem *sqlite.Error
	if !errors.As(err, &problem) {
		return err
	}
	switch problem.Code() & 0xff {
	case 5, 6:
		return fmt.Errorf("The board %s is busy with another writer. Try again in a moment.", slug)
	case 3, 8, 23:
		return fmt.Errorf("icebath can't write to the board %s, because its file %s or the folder it is in is read-only for your user. "+
			"Make them writable, then try again.", slug, path)
	case 10:
		return fmt.Errorf("The disk that holds the board %s reported an error as its file %s was read or written. Check the disk, then "+
			"try again.", slug, path)
	case 11, 26:
		return fmt.Errorf("The board %s is damaged (%s). /kanban --board %s repair checks it and keeps a copy aside first.", slug,
			said(problem), slug)
	case 13:
		return fmt.Errorf("The disk that holds the board %s is full. Free some space in %s, then try again.", slug, filepath.Dir(path))
	case 14:
		return fmt.Errorf("icebath can't open the file %s for the board %s. Check that the folder %s exists and that your user can "+
			"write to it.", path, slug, filepath.Dir(path))
	}
	return err
}

// Whether the file is shorter than the pages its header counts, as a disk that lost the end of a write leaves it. Never for a file that
// keeps a write-ahead log, whose newest pages wait in the log
func (s *Store) torn(ctx context.Context) bool {
	if s.wal.Load() {
		return false
	}
	var pages, size int64
	db := s.db.Load()
	if db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages) != nil || db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&size) != nil ||
		pages == 0 {
		return false
	}
	info, err := os.Stat(filepath.Join(s.folder, "kanban.db"))
	return err == nil && info.Size() < pages*size
}

// Whether the file the connections reach keeps a write-ahead log
func walMode(ctx context.Context, db *sql.DB) bool {
	var mode string
	return db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode) == nil && strings.EqualFold(mode, "wal")
}

// Runs the look on a connection of its own, no transaction held
func (s *Store) read(ctx context.Context, look func(q sqlitex.Querier) error) error {
	conn, err := s.db.Load().Conn(ctx)
	if err != nil {
		return plainly(s.slug, filepath.Join(s.folder, "kanban.db"), err)
	}
	defer conn.Close()
	return plainly(s.slug, filepath.Join(s.folder, "kanban.db"), look(conn))
}

// Whether the file at the board's path is still the one the store opened. Called holding the lock of the boards
func (s *Store) unchanged() bool {
	info, err := os.Stat(filepath.Join(s.folder, "kanban.db"))
	return err == nil && os.SameFile(info, s.file)
}

// Records the event of the task, of the run when not zero, with the payload as JSON
func (t *tx) event(task string, run int64, kind string, payload map[string]any) error {
	var of any
	if run != 0 {
		of = run
	}
	_, err := t.Exec(`INSERT INTO task_events (task_id, run_id, kind, payload, created_at) VALUES (?, ?, ?, ?, ?)`, task, of, kind,
		jsonText(payload), t.now.Unix())
	return err
}

// Adds a comment and its commented event. The id
func (t *tx) comment(task, author, body string) (int64, error) {
	return t.commented(task, author, body, 0)
}

// Adds a comment and its commented event, both of the run of the worker that wrote it on its own task, zero for anyone else. The id
func (t *tx) commented(task, author, body string, run int64) (int64, error) {
	author, body = strings.TrimSpace(author), strings.TrimSpace(body)
	switch {
	case body == "":
		return 0, errors.New("A comment needs some words.")
	case author == "":
		return 0, errors.New("A comment needs the name of who wrote it.")
	}
	if _, err := t.task(task); err != nil {
		return 0, err
	}
	added, err := t.Exec(`INSERT INTO task_comments (task_id, author, body, created_at, run_id) VALUES (?, ?, ?, ?, ?)`, task, author, body,
		t.now.Unix(), orNull(run))
	if err != nil {
		return 0, err
	}
	id, err := added.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, t.event(task, run, EventCommented, map[string]any{"author": author, "len": utf8.RuneCountInString(body)})
}

// Task of the id as the transaction reads it, ErrNoTask when there is none
func (t *tx) task(id string) (Task, error) {
	task, err := scanTask(t.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrNoTask
	}
	return task, err
}

// Run of the id as the transaction reads it
func (t *tx) run(id int64) (Run, error) {
	run, err := scanRun(t.QueryRow(`SELECT `+runColumns+` FROM task_runs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, errNoRun
	}
	return run, err
}

// Runs the work once the transaction committed, never when it rolled back
func (t *tx) later(work func()) {
	t.after = append(t.after, work)
}

// Queues the hooks of the event after the commit, under the settings of the profile
func (t *tx) fire(profile, task string, event hooks.Event) {
	boards := t.store.boards
	// The transaction carries no context, and hooks fired after it run for as long as icebath does
	t.later(func() { boards.Fire(boards.host.Context(), profile, task, event) })
}

// Settings of the profile, through the boards
func (s *Store) settings(profile string) *config.Config {
	return s.boards.Settings(profile)
}

// Folder of the scratch workspaces of the board's tasks
func (s *Store) workspaces() string {
	return filepath.Join(s.folder, "workspaces")
}

// Folder of the files kept with the board's tasks, one folder for each task
func (s *Store) attachments() string {
	return filepath.Join(s.folder, "attachments")
}

// Folder of the logs of the board's tasks
func (s *Store) logs() string {
	return filepath.Join(s.folder, "logs")
}

// Lock file the attempt that runs the task holds, attempts/<task>.lock
func (s *Store) lock(task string) string {
	return filepath.Join(s.folder, "attempts", task+".lock")
}

// Lock file held while an icebath passes over the board, pass.lock
func (s *Store) passLock() string {
	return filepath.Join(s.folder, "pass.lock")
}

// Passes the write-ahead log into the file and closes it
func (s *Store) close() error {
	db := s.db.Load()
	if _, err := db.Exec("PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Str("board", s.slug).Err(err).Msg("A board's write-ahead log was not passed into its file as it closed")
	}
	return db.Close()
}

// JSON of the value for a column: {} for a nil map, [] for a nil list
func jsonText(value any) string {
	switch v := value.(type) {
	case map[string]any:
		if v == nil {
			return "{}"
		}
	case []string:
		if v == nil {
			return "[]"
		}
	}
	data, err := json.Marshal(value)
	if err != nil {
		log.Warn().Err(err).Msg("A value of the board could not be written as JSON and was kept empty")
		return "{}"
	}
	return string(data)
}

// Object a JSON column holds, empty rather than nil when it holds none
func jsonMap(text string) map[string]any {
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// Marks of an IN list of n values: ?, ?, ?
func marks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// Store of the board in the folder, its file opened
func (b *Boards) openStore(ctx context.Context, slug, folder string) (*Store, error) {
	db, file, err := b.openFile(ctx, slug, folder)
	if err != nil {
		return nil, err
	}
	s := &Store{boards: b, slug: slug, folder: folder, file: file}
	s.db.Store(db)
	s.wal.Store(walMode(ctx, db))
	return s, nil
}

// Opens the store's file again in place of the one another program replaced or removed, the work going on with the store reaching the
// new one from its next statement. Called holding the lock of the boards
func (s *Store) reopen(ctx context.Context) error {
	log.Warn().Str("board", s.slug).Msg("A board's file was replaced or removed while icebath had it open, so it is opened again")
	db, file, err := s.boards.openFile(ctx, s.slug, s.folder)
	if err != nil {
		return err
	}
	s.file = file
	s.wal.Store(walMode(ctx, db))
	if old := s.db.Swap(db); old != nil {
		old.Close()
	}
	return nil
}

// Connections to the file of the board in the folder and the file they were made to: the file made owner only, a damaged one or one of
// another version of icebath moved aside with the user told, checked, and brought into the board's shape, one icebath of this computer
// at a time
func (b *Boards) openFile(ctx context.Context, slug, folder string) (*sql.DB, os.FileInfo, error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, nil, fmt.Errorf("The folder %s for the board %s can't be created: %s Check that your user can write there, or set Folder "+
			"in /settings under Task board › Dispatch.", folder, slug, strs.Sentence(err.Error()))
	}
	path := filepath.Join(folder, "kanban.db")
	var db *sql.DB
	err := sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		if !locked {
			log.Warn().Str("board", slug).Str("path", path).Msg("A board's first-open lock was not acquired within 5s. Opening " +
				"without it, and a damaged or incompatible file is left in place")
		} else if kind, size, err := sqlitex.Damaged(path); err != nil {
			return err
		} else if kind != "" {
			backup, err := sqlitex.Aside(path, kind)
			if err != nil {
				return fmt.Errorf("The board %s holds a damaged file, and it could not be moved aside: %s Move %s somewhere else, then "+
					"open the board again.", slug, strs.Sentence(err.Error()), path)
			}
			log.Error().Str("board", slug).Int64("bytes", size).Str("backup", backup).
				Msg("A board's file was damaged, so it was moved aside and the board starts empty")
			b.host.Tell(b.config, fmt.Sprintf("The board %s held a damaged file, moved aside to %s. The board starts empty.", slug, backup))
		}
		var err error
		db, err = b.connect(ctx, slug, path)
		if _, other := errors.AsType[*sqlitex.Mismatch](err); !other {
			return err
		}
		if !locked {
			return fmt.Errorf("The board %s was made by another version of icebath, and another icebath is setting it up right now. Try "+
				"again in a moment.", slug)
		}
		backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
		if err != nil {
			return fmt.Errorf("The board %s was made by another version of icebath, and its file could not be moved aside: %s Move %s "+
				"somewhere else, then open the board again.", slug, strs.Sentence(err.Error()), path)
		}
		log.Warn().Str("board", slug).Str("backup", backup).
			Msg("A board's file has another layout, so it was moved aside and the board starts empty")
		b.host.Tell(b.config, fmt.Sprintf("The board %s was created by another icebath version. Its file was moved to %s and the "+
			"board starts empty.", slug, backup))
		db, err = b.connect(ctx, slug, path)
		return err
	})
	if err != nil {
		return nil, nil, plainly(slug, path, err)
	}
	file, err := os.Stat(path)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return db, file, nil
}

// Connection string of a board's file: the pragmas every connection runs, and writes that take the write lock as they begin. The path is
// escaped, so a folder of any name opens the file in it, and the error tells of a path that can't be made whole
func (b *Boards) source(path string) (string, error) {
	wait := max(b.config.GetDuration(kanbanconfig.BusyTimeout).Milliseconds(), 1)
	pragmas := []string{fmt.Sprintf("busy_timeout(%d)", wait), "foreign_keys(1)", "synchronous(FULL)", "journal_size_limit(8388608)",
		"wal_autocheckpoint(100)", "secure_delete(1)", "cell_size_check(1)"}
	query := url.Values{"_pragma": pragmas, "_txlock": {"immediate"}}
	return sqlitex.URI(path, query.Encode())
}

// Opens the file of a board and readies it; a *sqlitex.Mismatch for a file of another version of icebath, which the caller moves aside
func (b *Boards) connect(ctx context.Context, slug, path string) (*sql.DB, error) {
	existing := false
	if info, err := os.Stat(path); err == nil && info.Size() > 0 {
		existing = true
	}
	// Made owner only before SQLite first opens it, whatever the umask
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		f.Close()
	}
	if existing {
		if err := b.examine(ctx, slug, path); err != nil {
			return nil, err
		}
	}
	uri, err := b.source(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if err := b.prepare(ctx, db, path); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Readies an open file: one another program made refused and one of another layout found before anything of it changes, its journal
// set, then its shape and the id of a board's file given in one transaction, so another icebath never sees them half made
func (b *Boards) prepare(ctx context.Context, db *sql.DB, path string) error {
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if id != 0 && id != application {
		return fmt.Errorf("The file %s is not an icebath board. Move it away, then open the board again.", path)
	}
	want, err := sqlitex.Declare(ctx, schema)
	if err != nil {
		return err
	}
	if _, err := sqlitex.Inspect(ctx, db, want); err != nil {
		return err
	}
	if err := b.journal(ctx, db, path); err != nil {
		return err
	}
	begun, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer begun.Rollback()
	plan, err := sqlitex.Reconcile(ctx, begun, want)
	if err != nil {
		return err
	}
	if len(plan.Added)+len(plan.Dropped) > 0 {
		remade := make([]string, len(plan.Dropped))
		for i, o := range plan.Dropped {
			remade[i] = o.Name
		}
		log.Info().Str("path", path).Strs("added", plan.Added).Strs("remade", remade).Msg("Brought a board's file into the current layout")
	}
	if _, err := begun.ExecContext(ctx, schema); err != nil {
		return err
	}
	if id == 0 {
		if _, err := begun.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", application)); err != nil {
			return err
		}
	}
	return begun.Commit()
}

// journal puts the file in write-ahead log mode. When the file system can't store a write-ahead log, it uses delete mode instead and warns
// once for the file. A file already in write-ahead log mode is not changed, and a file that another icebath has open in delete mode stays
// in delete mode, because SQLite changes the mode only while no other connection uses the file
func (b *Boards) journal(ctx context.Context, db *sql.DB, path string) error {
	if walMode(ctx, db) {
		return nil
	}
	var mode string
	err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode)
	switch {
	case err == nil && strings.EqualFold(mode, "wal"):
		return nil
	case err != nil && contended(err):
		log.Debug().Str("path", path).Msg("A board's file is held open in delete mode by another icebath, so it stays in that mode")
		return nil
	}
	if !b.warned[path] {
		b.warned[path] = true
		log.Warn().Str("path", path).Str("mode", mode).Err(err).
			Msg("A board's file can't keep a write-ahead log where it is, so it uses a delete journal, slower but working")
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil && !contended(err) {
		return err
	}
	return nil
}

// Checks an existing file whole before the board uses it, on a connection of its own closed after: index damage alone is mended with
// REINDEX once a copy is kept aside. Any other damage refuses the open with a copy kept aside, and the refusal stands with no check again
// while the file and its log keep their versions and were settled as the damage was found. One found while they had changed a moment
// before is checked again, read only, and told as it was when the damage stands. Called holding the lock of the boards
func (b *Boards) examine(ctx context.Context, slug, path string) error {
	found, known := b.refused[path]
	known = known && found.still(path)
	if known && found.settled {
		return found.err
	}
	delete(b.refused, path)
	refuse := func(backup string, messages []string) error {
		err := damage(slug, backup, messages)
		if kept := damagedNow(path, err); kept.file != "" {
			b.refused[path] = kept
		}
		log.Error().Str("board", slug).Str("backup", backup).Err(err).
			Msg("A board's file failed its integrity check, so the board was not opened")
		return err
	}
	// The damage found before, found again on the file as it was then: told as it was, with no other copy kept aside and no mend again
	again := func() error {
		b.refused[path] = damagedNow(path, found.err)
		return found.err
	}
	// A check that could not finish refuses the open for damage SQLite found on the way, with a copy kept aside, the probe closed first
	// so closing the copy's handles lets go of no lock of SQLite. Any other failure is said as it is
	failed := func(err error) error {
		switch {
		case broken(err) && known:
			return again()
		case broken(err):
			return refuse(keepAside(path), []string{said(err)})
		}
		return plainly(slug, path, err)
	}
	uri, err := b.source(path)
	if err != nil {
		return err
	}
	probe, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	var id int64
	if err := probe.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		probe.Close()
		return failed(err)
	}
	if id != 0 && id != application {
		probe.Close()
		return fmt.Errorf("The file %s is not an icebath board. Move it away, then open the board again.", path)
	}
	messages, ok, err := integrity(ctx, probe)
	probe.Close()
	switch {
	case err != nil:
		return failed(err)
	case ok:
		return nil
	case known:
		return again()
	}
	backup := keepAside(path)
	names := indexOnly(messages)
	if len(names) == 0 {
		return refuse(backup, messages)
	}
	log.Warn().Str("board", slug).Strs("indexes", names).Str("backup", backup).
		Msg("A board's file failed its integrity check only on its indexes, repairing them with REINDEX")
	probe, err = sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer probe.Close()
	after, ok, err := reindex(ctx, probe, names)
	switch {
	case err != nil && broken(err):
		return refuse(backup, []string{said(err)})
	case err != nil:
		return plainly(slug, path, err)
	case !ok:
		return refuse(backup, after)
	}
	log.Warn().Str("board", slug).Strs("indexes", names).Str("backup", backup).
		Msg("A board's indexes were mended with REINDEX, and its integrity check is clean now")
	return nil
}

// Damage an open found in a file, which stands while the file and its write-ahead log keep the versions they had as the damage found them
// (fsx.Settled), empty for a log that was not there, and the refusal the user was told. Settled says neither had changed a moment
// before: a refusal found while one had is checked again, read only, at the next open, as a change right after may keep its version
type damaged struct {
	file, log string
	settled   bool
	err       error
}

// The damage as the file at the path and its write-ahead log stand now, with the refusal told
func damagedNow(path string, err error) damaged {
	file, fileSettled := fsx.Settled(path)
	wal, walSettled := fsx.Settled(path + "-wal")
	return damaged{file: file, log: wal, settled: fileSettled && walSettled, err: err}
}

// Whether the file at the path and its write-ahead log keep the versions the damage found them at
func (d damaged) still(path string) bool {
	return d.file != "" && fsx.Version(path) == d.file && fsx.Version(path+"-wal") == d.log
}

// damage refuses to open a damaged board, with the integrity check's first finding in full and where a copy of the board's file is kept,
// when one could be made. /kanban repair lists every finding.
func damage(slug, backup string, messages []string) error {
	what := "its integrity check returned nothing"
	if len(messages) > 0 {
		what = strs.Line(messages[0])
	}
	if backup == "" {
		return fmt.Errorf("The board %s is damaged (%s). /kanban --board %s repair checks it again and keeps a copy aside first.", slug,
			what, slug)
	}
	return fmt.Errorf("The board %s is damaged (%s), and a copy of its file is kept at %s. /kanban --board %s repair checks it again.",
		slug, what, backup, slug)
}

// What SQLite said, without the number of its code
func said(err error) string {
	text := err.Error()
	if open := strings.LastIndex(text, " ("); open > 0 && strings.HasSuffix(text, ")") {
		if digits := text[open+2 : len(text)-1]; digits != "" && strings.Trim(digits, "0123456789") == "" {
			return text[:open]
		}
	}
	return text
}
