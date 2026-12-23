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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Store manages an open SQLite database for a single kanban board.
type Store struct {
	// Parent Boards registry providing config and runtime services.
	boards *Boards
	slug   string
	folder string
	// Active database handle, swapped atomically if the file is replaced on disk.
	db atomic.Pointer[sql.DB]
	// FileInfo snapshot taken at open under b.mu to detect replacement.
	file os.FileInfo
	// True when the database uses WAL journal mode.
	wal atomic.Bool
	// Serializes task log writes and WAL checkpoint timestamps.
	mu sync.Mutex
	// Timestamp of the last WAL checkpoint.
	checkpointed time.Time
}

// Slug returns the board slug.
func (s *Store) Slug() string {
	return s.slug
}

// Folder returns the board directory path.
func (s *Store) Folder() string {
	return s.folder
}

// tx wraps a write transaction and post-commit callbacks.
type tx struct {
	*sql.Tx
	store *Store
	now   time.Time
	after []func()
}

// errNoRun is returned when a requested run ID does not exist.
var errNoRun = errors.New("Run not found on the board. Run /kanban runs to list task runs.")

// write executes change in an IMMEDIATE transaction with busy-lock retries and runs post-commit hooks.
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
					Msg("Database file truncated below expected page size after commit")
				return fmt.Errorf("Board %s database file was truncated during write. Run /kanban --board %s repair to inspect it.",
					s.slug, s.slug)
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
			log.Warn().Str("board", s.slug).Dur("wait", wait).Msg("Board database remained locked beyond busy timeout")
			return fmt.Errorf("Board %s is busy with another writer. Try again shortly.", s.slug)
		}
		if err := s.pause(ctx); err != nil {
			return err
		}
	}
}

// pause sleeps 20-150ms with jitter before retrying a locked write.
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

// contended reports whether err is a SQLite BUSY or LOCKED error.
func contended(err error) bool {
	var problem *sqlite.Error
	if errors.As(err, &problem) {
		code := problem.Code() & 0xff
		return code == 5 || code == 6
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "database is locked") || strings.Contains(text, "database is busy")
}

// plainly translates common SQLite errors into actionable user messages.
func plainly(slug, path string, err error) error {
	var problem *sqlite.Error
	if !errors.As(err, &problem) {
		return err
	}
	switch problem.Code() & 0xff {
	case 5, 6:
		return fmt.Errorf("Board %s is busy with another writer. Try again shortly.", slug)
	case 3, 8, 23:
		return fmt.Errorf("Cannot write to board %s because %s or its parent directory is read-only. Fix permissions and retry.",
			slug, path)
	case 10:
		return fmt.Errorf("Disk I/O error reading or writing board %s (%s). Check disk health and retry.", slug, path)
	case 11, 26:
		return fmt.Errorf("Board %s database is corrupt (%s). Run /kanban --board %s repair to back up and check it.", slug,
			said(problem), slug)
	case 13:
		return fmt.Errorf("Disk full while writing board %s. Free space in %s and retry.", slug, filepath.Dir(path))
	case 14:
		return fmt.Errorf("Cannot open %s for board %s. Verify %s exists and is writable.", path, slug, filepath.Dir(path))
	}
	return err
}

// torn checks for non-WAL database truncation against SQLite page count and size.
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

// walMode reports whether db is currently in WAL journal mode.
func walMode(ctx context.Context, db *sql.DB) bool {
	var mode string
	return db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode) == nil && strings.EqualFold(mode, "wal")
}

// read executes look on a dedicated connection without a write transaction.
func (s *Store) read(ctx context.Context, look func(q sqlitex.Querier) error) error {
	conn, err := s.db.Load().Conn(ctx)
	if err != nil {
		return plainly(s.slug, filepath.Join(s.folder, "kanban.db"), err)
	}
	defer conn.Close()
	return plainly(s.slug, filepath.Join(s.folder, "kanban.db"), look(conn))
}

// unchanged reports whether kanban.db on disk still matches the opened file. The caller holds b.mu.
func (s *Store) unchanged() bool {
	info, err := os.Stat(filepath.Join(s.folder, "kanban.db"))
	return err == nil && os.SameFile(info, s.file)
}

// event inserts a task event row with optional run ID and JSON payload.
func (t *tx) event(task string, run int64, kind string, payload map[string]any) error {
	var of any
	if run != 0 {
		of = run
	}
	_, err := t.Exec(`INSERT INTO task_events (task_id, run_id, kind, payload, created_at) VALUES (?, ?, ?, ?, ?)`, task, of, kind,
		jsonText(payload), t.now.Unix())
	return err
}

// comment inserts a task comment and event with no associated run ID.
func (t *tx) comment(task, author, body string) (int64, error) {
	return t.commented(task, author, body, 0)
}

// commented inserts a task comment and event, attributing run if non-zero.
func (t *tx) commented(task, author, body string, run int64) (int64, error) {
	author, body = strings.TrimSpace(author), strings.TrimSpace(body)
	switch {
	case body == "":
		return 0, errors.New("Comment text cannot be empty.")
	case author == "":
		return 0, errors.New("Comment author is required.")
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

// task fetches a task by ID within tx, returning ErrNoTask if missing.
func (t *tx) task(id string) (Task, error) {
	task, err := scanTask(t.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrNoTask
	}
	return task, err
}

// run fetches a run by ID within tx, returning errNoRun if missing.
func (t *tx) run(id int64) (Run, error) {
	run, err := scanRun(t.QueryRow(`SELECT `+runColumns+` FROM task_runs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, errNoRun
	}
	return run, err
}

// later schedules work to run after the transaction commits.
func (t *tx) later(work func()) {
	t.after = append(t.after, work)
}

// fire queues a hook dispatch after commit using the runner context.
func (t *tx) fire(profile, task string, event hooks.Event) {
	boards := t.store.boards
	// Post-commit hooks outlive the RPC context and use the runner lifecycle context.
	t.later(func() { boards.Fire(boards.host.Context(), profile, task, event) })
}

// settings returns the Config for profile.
func (s *Store) settings(profile string) *config.Config {
	return s.boards.Settings(profile)
}

// workspaces returns the board's scratch workspaces directory.
func (s *Store) workspaces() string {
	return filepath.Join(s.folder, "workspaces")
}

// attachments returns the board's attachments root directory.
func (s *Store) attachments() string {
	return filepath.Join(s.folder, "attachments")
}

// logs returns the board's task logs directory.
func (s *Store) logs() string {
	return filepath.Join(s.folder, "logs")
}

// lock returns the attempt lock file path for task.
func (s *Store) lock(task string) string {
	return filepath.Join(s.folder, "attempts", task+".lock")
}

// passLock returns the dispatcher pass lock file path.
func (s *Store) passLock() string {
	return filepath.Join(s.folder, "pass.lock")
}

// close checkpoints the WAL and closes the database.
func (s *Store) close() error {
	db := s.db.Load()
	if _, err := db.Exec("PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Str("board", s.slug).Err(err).Msg("Failed to checkpoint board WAL on close")
	}
	return db.Close()
}

// jsonText marshals value to JSON, defaulting nil maps to {} and nil slices to [].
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
		log.Warn().Err(err).Msg("Failed to marshal board JSON value, storing {}")
		return "{}"
	}
	return string(data)
}

// jsonMap unmarshals a JSON object string, returning an empty map on failure.
func jsonMap(text string) map[string]any {
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// marks returns n comma-separated SQL placeholders.
func marks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// openStore opens the board database in folder and wraps it in a Store.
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

// reopen replaces the Store's database pool after the underlying file changed on disk. The caller holds b.mu.
func (s *Store) reopen(ctx context.Context) error {
	log.Warn().Str("board", s.slug).Msg("Board database replaced or removed on disk, reopening")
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

// openFile initializes the board directory and opens kanban.db, backing up corrupt or mismatched databases.
func (b *Boards) openFile(ctx context.Context, slug, folder string) (*sql.DB, os.FileInfo, error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, nil, fmt.Errorf("Cannot create directory %s for board %s: %s Check permissions or configure Folder "+
			"in /settings under Task board › Dispatch.", folder, slug, strs.Sentence(err.Error()))
	}
	path := filepath.Join(folder, "kanban.db")
	var db *sql.DB
	err := sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		if !locked {
			log.Warn().Str("board", slug).Str("path", path).Msg("Timed out waiting for board first-open lock after 5s; " +
				"opening without backing up corrupt or mismatched files")
		} else if kind, size, err := sqlitex.Damaged(path); err != nil {
			return err
		} else if kind != "" {
			backup, err := sqlitex.Aside(path, kind)
			if err != nil {
				return fmt.Errorf("Board %s database is corrupt and could not be backed up: %s Move %s elsewhere and reopen the board.",
					slug, strs.Sentence(err.Error()), path)
			}
			log.Error().Str("board", slug).Int64("bytes", size).Str("backup", backup).
				Msg("Corrupt board database backed up, starting fresh")
			b.host.Tell(b.config, fmt.Sprintf("Board %s database was corrupt, so it was moved to %s and the board starts empty.", slug,
				backup))
		}
		var err error
		db, err = b.connect(ctx, slug, path)
		if _, other := errors.AsType[*sqlitex.Mismatch](err); !other {
			return err
		}
		if !locked {
			return fmt.Errorf("Board %s was created by another icebath version and another process is currently initializing it. "+
				"Try again shortly.", slug)
		}
		backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
		if err != nil {
			return fmt.Errorf("Board %s was created by another icebath version and could not be backed up: %s Move %s elsewhere and "+
				"reopen the board.", slug, strs.Sentence(err.Error()), path)
		}
		log.Warn().Str("board", slug).Str("backup", backup).
			Msg("Incompatible board database layout backed up, starting fresh")
		b.host.Tell(b.config, fmt.Sprintf("Board %s was created by another icebath version, so it was moved to %s and the board starts "+
			"empty.", slug, backup))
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

// source builds a SQLite connection URI with busy timeout, pragmas, and immediate write locking.
func (b *Boards) source(path string) (string, error) {
	wait := max(b.config.GetDuration(kanbanconfig.BusyTimeout).Milliseconds(), 1)
	pragmas := []string{fmt.Sprintf("busy_timeout(%d)", wait), "foreign_keys(1)", "synchronous(FULL)", "journal_size_limit(8388608)",
		"wal_autocheckpoint(100)", "secure_delete(1)", "cell_size_check(1)"}
	query := url.Values{"_pragma": pragmas, "_txlock": {"immediate"}}
	return sqlitex.URI(path, query.Encode())
}

// connect validates any existing database, opens kanban.db, and applies the schema.
func (b *Boards) connect(ctx context.Context, slug, path string) (*sql.DB, error) {
	existing := false
	if info, err := os.Stat(path); err == nil && info.Size() > 0 {
		existing = true
	}
	// Create the file with owner-only permissions before SQLite opens it.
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

// prepare verifies application_id, configures journal mode, and reconciles the schema in one transaction.
func (b *Boards) prepare(ctx context.Context, db *sql.DB, path string) error {
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if id != 0 && id != application {
		return fmt.Errorf("File %s is not an icebath board. Move it aside and reopen the board.", path)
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
		log.Info().Str("path", path).Strs("added", plan.Added).Strs("remade", remade).Msg("Migrated board database schema")
	}
	if _, err := begun.ExecContext(ctx, schema); err != nil {
		return err
	}
	// The history names the event IDs of this database, so a cursor of another database once kept under the same slug is never read in
	// this one.
	if _, err := begun.ExecContext(ctx, `INSERT OR IGNORE INTO board_meta (key, value) VALUES (?, ?)`, metaHistory,
		strs.Random(16)); err != nil {
		return err
	}
	if id == 0 {
		if _, err := begun.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", application)); err != nil {
			return err
		}
	}
	return begun.Commit()
}

// journal enables WAL mode when supported, falling back to DELETE mode on filesystems that do not support WAL.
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
		log.Debug().Str("path", path).Msg("Board database is in DELETE mode in another process, preserving DELETE mode")
		return nil
	}
	if !b.warned[path] {
		b.warned[path] = true
		log.Warn().Str("path", path).Str("mode", mode).Err(err).
			Msg("WAL mode unsupported for board database, falling back to DELETE journal")
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil && !contended(err) {
		return err
	}
	return nil
}

// examine validates an existing database via integrity_check, reindexing index-only corruption or caching non-repairable failures. The
// caller holds b.mu.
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
			Msg("Board database failed integrity check, refusing to open")
		return err
	}
	// Re-cache previously detected corruption without creating duplicate backups.
	again := func() error {
		b.refused[path] = damagedNow(path, found.err)
		return found.err
	}
	// Close the probe connection before copying corrupt files so SQLite locks are not dropped.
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
		return fmt.Errorf("File %s is not an icebath board. Move it aside and reopen the board.", path)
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
		Msg("Board database has index-only corruption, repairing with REINDEX")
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
		Msg("Repaired board indexes with REINDEX, integrity check passed")
	return nil
}

// damaged caches a corrupt database refusal and its stable file/WAL version stamps.
type damaged struct {
	file, log string
	settled   bool
	err       error
}

// damagedNow captures current version stamps for path and its WAL file.
func damagedNow(path string, err error) damaged {
	file, fileSettled := fsx.Settled(path)
	wal, walSettled := fsx.Settled(path + "-wal")
	return damaged{file: file, log: wal, settled: fileSettled && walSettled, err: err}
}

// still reports whether path and its WAL file still match the cached stamps.
func (d damaged) still(path string) bool {
	return d.file != "" && fsx.Version(path) == d.file && fsx.Version(path+"-wal") == d.log
}

// damage formats a corruption error including the first integrity finding and backup path.
func damage(slug, backup string, messages []string) error {
	what := "integrity check returned no details"
	if len(messages) > 0 {
		what = strs.Line(messages[0])
	}
	if backup == "" {
		return fmt.Errorf("Board %s is corrupt (%s). Run /kanban --board %s repair to check and back it up.", slug,
			what, slug)
	}
	return fmt.Errorf("Board %s is corrupt (%s). A backup is saved at %s. Run /kanban --board %s repair to check it again.",
		slug, what, backup, slug)
}

// said strips a trailing numeric SQLite error code suffix from err.Error().
func said(err error) string {
	text := err.Error()
	if open := strings.LastIndex(text, " ("); open > 0 && strings.HasSuffix(text, ")") {
		if digits := text[open+2 : len(text)-1]; digits != "" && strings.Trim(digits, "0123456789") == "" {
			return text[:open]
		}
	}
	return text
}
