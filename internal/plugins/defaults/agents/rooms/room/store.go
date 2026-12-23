package room

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"modernc.org/sqlite"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// fileName is the SQLite database filename in the rooms directory.
const fileName = "rooms.db"

// lockWait is the maximum time a write waits for another icebath process holding the database lock.
const lockWait = 10 * time.Second

// ErrBusy is returned when another writer holds the database lock for the entire lockWait duration.
var ErrBusy = errors.New("The rooms database is busy with another writer. Try again shortly.")

// ErrPaused is returned when a member's profile is paused and cannot start replies yet.
var ErrPaused = errors.New("The profile is paused. The reply starts when it is resumed.")

// Store manages the shared rooms SQLite database, including rooms, members, event logs, tasks, leases, and attachments.
type Store struct {
	// config provides the shared data directory for the rooms database.
	config *config.Config
	// host delivers user-facing notifications when a corrupt database is moved aside.
	host *runner.Runner
	// mu guards open/close transitions and the fields below.
	mu sync.Mutex
	db *sql.DB
	// authority is this installation's room host ID, and secret is the grant signing key read from the database.
	authority string
	secret    []byte
	// closed is set once the store is closed during shutdown.
	closed bool
	// warned prevents repeating the delete-journal fallback warning.
	warned bool
	// feed reports database changes to Changes and Others waiters, started on first use and stopped by Close and Unload.
	feed *feed
}

func New(cfg *config.Config, host *runner.Runner) *Store {
	return &Store{config: cfg, host: host}
}

// Folder returns the shared rooms directory containing the database and attachment blobs.
func (s *Store) Folder() string {
	return filepath.Join(s.config.Dir(), "rooms")
}

// Authority returns this installation's host ID for rooms created here.
func (s *Store) Authority(ctx context.Context) (string, error) {
	if _, err := s.open(ctx); err != nil {
		return "", err
	}
	return s.self(), nil
}

// self returns the cached installation authority ID.
func (s *Store) self() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authority
}

// Close checkpoints the write-ahead log and closes the store permanently.
func (s *Store) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.unfeed()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	db := s.db
	s.db = nil
	if _, err := db.Exec("PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Err(err).Msg("Failed to checkpoint the rooms write-ahead log on close")
	}
	return db.Close()
}

// tx wraps an active write transaction with its start timestamp.
type tx struct {
	*sql.Tx
	now time.Time
}

// stamp returns the transaction timestamp in Unix milliseconds.
func (t *tx) stamp() int64 {
	return t.now.UnixMilli()
}

// write executes change in an IMMEDIATE transaction, retrying lock contention up to lockWait.
// Because change may run multiple times on retry, it must reset any output variables at the start of each attempt.
func (s *Store) write(ctx context.Context, change func(t *tx) error) error {
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	start := time.Now()
	for {
		t := &tx{now: time.Now()}
		err := func() error {
			begun, err := db.BeginTx(ctx, nil)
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
			s.touched()
			return nil
		}
		if !contended(err) {
			return plainly(s.path(), err)
		}
		if time.Since(start) >= lockWait {
			log.Warn().Dur("wait", lockWait).Msg("Rooms database remained locked by another writer for the full lock wait")
			return ErrBusy
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

// read runs look inside a read-only snapshot transaction on a dedicated connection.
func (s *Store) read(ctx context.Context, look func(q sqlitex.Querier) error) error {
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return plainly(s.path(), err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return plainly(s.path(), err)
	}
	// Roll back using a non-cancellable context so the pooled connection is always returned clean.
	defer conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	return plainly(s.path(), look(conn))
}

// pause sleeps for a jittered 20-150 ms backoff before retrying a contended write.
func pause(ctx context.Context) error {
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

// plainly translates common SQLite file errors into actionable user-facing messages.
func plainly(path string, err error) error {
	var problem *sqlite.Error
	if !errors.As(err, &problem) {
		return err
	}
	switch problem.Code() & 0xff {
	case 5, 6:
		return ErrBusy
	case 3, 8, 23:
		return fmt.Errorf("icebath cannot write to the rooms database because %s or its folder is read-only. Make them writable and try again.", path)
	case 10:
		return fmt.Errorf("Disk I/O error while reading or writing rooms database %s. Check the disk and try again.", path)
	case 11, 26:
		return fmt.Errorf("The rooms database %s is corrupt. Move it away and reopen rooms to start fresh.", path)
	case 13:
		return fmt.Errorf("The disk containing rooms storage is full. Free space in %s and try again.", filepath.Dir(path))
	case 14:
		return fmt.Errorf("icebath cannot open rooms database %s. Verify that %s exists and is writable.", path, filepath.Dir(path))
	}
	return err
}

// path returns the full path to the rooms SQLite file.
func (s *Store) path() string {
	return filepath.Join(s.Folder(), fileName)
}

// open lazily opens and initializes the rooms database, moving aside corrupt or incompatible files and notifying the user.
func (s *Store) open(ctx context.Context) (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	if s.db != nil {
		return s.db, nil
	}
	folder, path := s.Folder(), s.path()
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, fmt.Errorf("Cannot create rooms folder %s: %s Check directory permissions.", folder,
			strs.Sentence(err.Error()))
	}
	var db *sql.DB
	err := sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		if !locked {
			log.Warn().Str("path", path).Msg("Timed out waiting 5s for rooms first-open lock; opening without moving corrupt or incompatible files")
		} else if kind, size, err := sqlitex.Damaged(path); err != nil {
			return err
		} else if kind != "" {
			backup, err := sqlitex.Aside(path, kind)
			if err != nil {
				return fmt.Errorf("The rooms database is corrupt and could not be moved: %s Move %s away manually and reopen rooms.",
					strs.Sentence(err.Error()), path)
			}
			log.Error().Int64("bytes", size).Str("backup", backup).Msg("Corrupt rooms database moved aside; starting with empty rooms")
			s.host.Tell(s.config, fmt.Sprintf("The rooms database was corrupt, so it was moved to %s. Starting with empty rooms.", backup))
		}
		var err error
		db, err = s.connect(ctx, path)
		if _, other := errors.AsType[*sqlitex.Mismatch](err); !other {
			return err
		}
		if !locked {
			return errors.New("The rooms database was created by another version of icebath and is currently being set up by another instance. Try again shortly.")
		}
		backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
		if err != nil {
			return fmt.Errorf("The rooms database was created by another version of icebath and could not be moved: %s Move %s away manually and reopen rooms.",
				strs.Sentence(err.Error()), path)
		}
		log.Warn().Str("backup", backup).Msg("Incompatible rooms database moved aside; starting with empty rooms")
		s.host.Tell(s.config, fmt.Sprintf("The rooms database was created by another version of icebath, so it was moved to %s. Starting with empty rooms.", backup))
		db, err = s.connect(ctx, path)
		return err
	})
	if err != nil {
		return nil, plainly(path, err)
	}
	authority, err := identify(ctx, db)
	if err != nil {
		db.Close()
		return nil, plainly(path, err)
	}
	s.db, s.authority = db, authority
	return db, nil
}

// source builds the SQLite connection URI with required pragmas and immediate write transactions.
func source(path string) (string, error) {
	pragmas := []string{fmt.Sprintf("busy_timeout(%d)", lockWait.Milliseconds()), "foreign_keys(1)", "synchronous(FULL)",
		"journal_size_limit(8388608)"}
	query := url.Values{"_pragma": pragmas, "_txlock": {"immediate"}}
	return sqlitex.URI(path, query.Encode())
}

// connect opens the database file with 0600 permissions and applies the schema.
func (s *Store) connect(ctx context.Context, path string) (*sql.DB, error) {
	// Ensure 0600 permissions regardless of umask before SQLite opens the file.
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		f.Close()
	}
	uri, err := source(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	// One connection beyond the four for reads and writes stays with the change feed while anyone waits on it.
	db.SetMaxOpenConns(5)
	if err := s.prepare(ctx, db, path); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// prepare verifies the application ID and schema, configures the journal mode, and reconciles missing schema objects atomically.
func (s *Store) prepare(ctx context.Context, db *sql.DB, path string) error {
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if id != 0 && id != application {
		return fmt.Errorf("The file %s is not an icebath rooms database. Move it away and reopen rooms.", path)
	}
	want, err := sqlitex.Declare(ctx, schema)
	if err != nil {
		return err
	}
	if _, err := sqlitex.Inspect(ctx, db, want); err != nil {
		return err
	}
	if err := s.journal(ctx, db, path); err != nil {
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
		log.Info().Str("path", path).Strs("added", plan.Added).Strs("remade", remade).
			Msg("Migrated rooms database to current schema")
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

// walMode reports whether the database connection is using WAL journal mode.
func walMode(ctx context.Context, db *sql.DB) bool {
	var mode string
	return db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode) == nil && strings.EqualFold(mode, "wal")
}

// journal switches the database to WAL mode, falling back to DELETE mode with a one-time warning if the filesystem does not support WAL.
func (s *Store) journal(ctx context.Context, db *sql.DB, path string) error {
	if walMode(ctx, db) {
		return nil
	}
	var mode string
	err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode)
	switch {
	case err == nil && strings.EqualFold(mode, "wal"):
		return nil
	case err != nil && contended(err):
		log.Debug().Str("path", path).Msg("Another icebath instance has the rooms database open in delete mode; keeping delete mode")
		return nil
	}
	if !s.warned {
		s.warned = true
		log.Warn().Str("path", path).Str("mode", mode).Err(err).
			Msg("Rooms database location does not support write-ahead logging; falling back to delete journal mode")
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil && !contended(err) {
		return err
	}
	return nil
}

// identify initializes and returns the persistent installation authority ID stored in meta.
func identify(ctx context.Context, db *sql.DB) (string, error) {
	minted := "install:" + strs.Random(16)
	if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO meta (name, value) VALUES ('authority', ?)`, minted); err != nil {
		return "", err
	}
	var authority string
	err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE name = 'authority'`).Scan(&authority)
	return authority, err
}

// scanner is satisfied by *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// marks returns n comma-separated SQLite parameter placeholders.
func marks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// moment converts a nullable Unix millisecond timestamp to time.Time.
func moment(ms sql.NullInt64) time.Time {
	if !ms.Valid {
		return time.Time{}
	}
	return time.UnixMilli(ms.Int64)
}

// flag converts a boolean to SQLite integer 1 or 0.
func flag(yes bool) int {
	if yes {
		return 1
	}
	return 0
}

// one reports whether a SQL update modified exactly one row.
func one(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
