package mail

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

// Database filename inside the bots directory.
const fileName = "bots.db"

// Maximum duration a write waits on SQLite lock contention.
const lockWait = 10 * time.Second

// Store manages the shared SQLite database for inter-bot deliveries, loop guard pauses, and exchange chains.
type Store struct {
	// Shared config providing the base data directory.
	config *config.Config
	// Runner host notified when a corrupt or incompatible database is moved aside.
	host *runner.Runner
	// Guards database open/close state and fields below.
	mu sync.Mutex
	db *sql.DB
	// Persistent instance ID for this icebath installation.
	icebath string
	// Prevents reopening after Close or Release until Reopen is called.
	closed bool
	// Tracks whether the DELETE-journal fallback warning was already logged.
	warned bool
	// Broadcast channel replaced whenever a local write transaction commits.
	stirMu  sync.Mutex
	stirred chan struct{}
}

func New(cfg *config.Config, host *runner.Runner) *Store {
	return &Store{config: cfg, host: host, stirred: make(chan struct{})}
}

// Stirred returns a channel closed when the next local write transaction commits.
func (s *Store) Stirred() <-chan struct{} {
	s.stirMu.Lock()
	defer s.stirMu.Unlock()
	return s.stirred
}

// stir closes and replaces the Stirred notification channel.
func (s *Store) stir() {
	s.stirMu.Lock()
	defer s.stirMu.Unlock()
	close(s.stirred)
	s.stirred = make(chan struct{})
}

// Files returns the database and WAL file paths watched for external writes.
func (s *Store) Files() []string {
	return []string{s.Path(), s.Path() + "-wal"}
}

// Folder returns the shared bots data directory.
func (s *Store) Folder() string {
	return filepath.Join(s.config.Dir(), "bots")
}

// Path returns the full path to the bots SQLite database.
func (s *Store) Path() string {
	return filepath.Join(s.Folder(), fileName)
}

// Icebath returns the persistent instance ID stored in the bots database.
func (s *Store) Icebath(ctx context.Context) (string, error) {
	if _, err := s.open(ctx); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.icebath, nil
}

// Close checkpoints the WAL and permanently closes the store.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return s.shut()
}

// Release temporarily closes the database so a restore can overwrite it.
func (s *Store) Release() error {
	return s.Close()
}

// Reopen clears the closed flag so the next operation reopens the database.
func (s *Store) Reopen() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.shut(); err != nil {
		return err
	}
	s.closed = false
	return nil
}

// shut checkpoints the WAL and closes s.db. Caller must hold s.mu.
func (s *Store) shut() error {
	if s.db == nil {
		return nil
	}
	db := s.db
	s.db = nil
	if _, err := db.Exec("PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Err(err).Msg("Could not checkpoint bot message store WAL on close")
	}
	return db.Close()
}

// tx wraps a SQLite write transaction with a consistent timestamp.
type tx struct {
	*sql.Tx
	now time.Time
}

// stamp returns the transaction timestamp in Unix milliseconds.
func (t *tx) stamp() int64 {
	return t.now.UnixMilli()
}

// write runs change inside an IMMEDIATE transaction, retrying lock contention up to lockWait.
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
			s.stir()
			return nil
		}
		if !contended(err) {
			return plainly(s.Path(), err)
		}
		if time.Since(start) >= lockWait {
			log.Warn().Dur("wait", lockWait).Msg("Bot message database remained locked for the full wait timeout")
			return ErrBusy
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

// read executes look inside a snapshot read transaction on a dedicated connection.
func (s *Store) read(ctx context.Context, look func(q sqlitex.Querier) error) error {
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return plainly(s.Path(), err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return plainly(s.Path(), err)
	}
	// Always roll back the read snapshot even if ctx was cancelled so the connection returns clean.
	defer conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	return plainly(s.Path(), look(conn))
}

// pause sleeps 20-150 ms with jitter between lock retries.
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

// contended reports whether err is a SQLite busy/locked error.
func contended(err error) bool {
	var problem *sqlite.Error
	if errors.As(err, &problem) {
		code := problem.Code() & 0xff
		return code == 5 || code == 6
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "database is locked") || strings.Contains(text, "database is busy")
}

// plainly translates SQLite errors into actionable user-facing messages.
func plainly(path string, err error) error {
	var problem *sqlite.Error
	if !errors.As(err, &problem) {
		return err
	}
	switch problem.Code() & 0xff {
	case 5, 6:
		return ErrBusy
	case 3, 8, 23:
		return fmt.Errorf("icebath cannot write bot messages because %s or its folder is read-only. Make them writable and try again.", path)
	case 10:
		return fmt.Errorf("Disk error while accessing bot message database %s. Check the disk and try again.", path)
	case 11, 26:
		return fmt.Errorf("The bot message database %s is corrupt. Move it aside and reopen bots to start with an empty store.", path)
	case 13:
		return fmt.Errorf("Disk full while writing bot messages. Free space in %s and try again.", filepath.Dir(path))
	case 14:
		return fmt.Errorf("icebath cannot open bot message database %s. Verify that %s exists and is writable.", path, filepath.Dir(path))
	}
	return err
}

// open lazily initializes the SQLite pool, handling corruption/schema recovery and instance identification.
func (s *Store) open(ctx context.Context) (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	if s.db != nil {
		return s.db, nil
	}
	folder, path := s.Folder(), s.Path()
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, fmt.Errorf("Cannot create bots folder %s: %s Check directory permissions.", folder,
			strs.Sentence(err.Error()))
	}
	var db *sql.DB
	err := sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		if !locked {
			log.Warn().Str("path", path).Msg("Could not acquire first-open lock within 5s; opening without recovery checks")
		} else if kind, size, err := sqlitex.Damaged(path); err != nil {
			return err
		} else if kind != "" {
			backup, err := sqlitex.Aside(path, kind)
			if err != nil {
				return fmt.Errorf("The bot message database is corrupt and could not be moved aside: %s Move %s aside and reopen bots.",
					strs.Sentence(err.Error()), path)
			}
			log.Error().Int64("bytes", size).Str("backup", backup).Msg("Corrupt bot message database moved aside; starting empty")
			s.host.Tell(s.config, fmt.Sprintf("The bot message database was corrupt and moved to %s. Starting with an empty store.", backup))
		}
		var err error
		db, err = s.connect(ctx, path)
		if _, other := errors.AsType[*sqlitex.Mismatch](err); !other {
			return err
		}
		if !locked {
			return errors.New("The bot message database belongs to another icebath version that is migrating it now. Try again in a moment.")
		}
		backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
		if err != nil {
			return fmt.Errorf("The bot message database belongs to another icebath version and could not be moved aside: "+
				"%s Move %s aside and reopen bots.", strs.Sentence(err.Error()), path)
		}
		log.Warn().Str("backup", backup).Msg("Incompatible bot message database layout moved aside; starting empty")
		s.host.Tell(s.config, fmt.Sprintf("The bot message database belongs to another icebath version and was moved to %s. "+
			"Starting with an empty store.", backup))
		db, err = s.connect(ctx, path)
		return err
	})
	if err != nil {
		return nil, plainly(path, err)
	}
	icebath, err := identify(ctx, db)
	if err != nil {
		db.Close()
		return nil, plainly(path, err)
	}
	s.db, s.icebath = db, icebath
	return db, nil
}

// source builds the SQLite connection URI with pragmas and immediate write transactions.
func source(path string) (string, error) {
	pragmas := []string{fmt.Sprintf("busy_timeout(%d)", lockWait.Milliseconds()), "foreign_keys(1)", "synchronous(FULL)",
		"journal_size_limit(8388608)"}
	query := url.Values{"_pragma": pragmas, "_txlock": {"immediate"}}
	return sqlitex.URI(path, query.Encode())
}

// connect opens and prepares the SQLite database, returning *sqlitex.Mismatch on incompatible schemas.
func (s *Store) connect(ctx context.Context, path string) (*sql.DB, error) {
	// Create the file owner-only regardless of umask before SQLite opens it.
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
	db.SetMaxOpenConns(4)
	if err := s.prepare(ctx, db, path); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// prepare validates application_id and schema, configures journaling, and reconciles missing schema objects atomically.
func (s *Store) prepare(ctx context.Context, db *sql.DB, path string) error {
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if id != 0 && id != application {
		return fmt.Errorf("File %s is not an icebath bot message database. Move it aside and reopen bots.", path)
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
			Msg("Migrated bot message database schema")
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

// walMode reports whether the database is already using WAL journaling.
func walMode(ctx context.Context, db *sql.DB) bool {
	var mode string
	return db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode) == nil && strings.EqualFold(mode, "wal")
}

// journal enables WAL mode, falling back to DELETE mode with a one-time warning if unsupported. Caller holds s.mu.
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
		log.Debug().Str("path", path).Msg("Another process has the bot message database open in DELETE journal mode; keeping DELETE mode")
		return nil
	}
	if !s.warned {
		s.warned = true
		log.Warn().Str("path", path).Str("mode", mode).Err(err).
			Msg("Bot message database filesystem does not support WAL; using slower DELETE journal")
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil && !contended(err) {
		return err
	}
	return nil
}

// identify reads or initializes the persistent icebath instance ID in meta.
func identify(ctx context.Context, db *sql.DB) (string, error) {
	minted := "icebath:" + strs.Random(16)
	if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO meta (name, value) VALUES ('icebath', ?)`, minted); err != nil {
		return "", err
	}
	var icebath string
	err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE name = 'icebath'`).Scan(&icebath)
	return icebath, err
}

// scanner abstracts *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// marks returns n comma-separated SQLite parameter placeholders.
func marks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// moment converts a nullable Unix-ms timestamp to time.Time.
func moment(ms sql.NullInt64) time.Time {
	if !ms.Valid || ms.Int64 == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms.Int64)
}

// millis converts a time.Time to Unix milliseconds, or 0 if zero.
func millis(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UnixMilli()
}

// flag converts a boolean to 1 or 0.
func flag(yes bool) int {
	if yes {
		return 1
	}
	return 0
}

// one reports whether err is nil and exactly one row was affected.
func one(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
