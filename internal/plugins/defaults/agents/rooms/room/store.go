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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the file of the rooms in their folder
const fileName = "rooms.db"

// How long a write waits while another icebath holds the lock of the file
const lockWait = 10 * time.Second

// What a write or a read gives when another writer held the file for the whole lock wait: nothing was written, and the same call made
// a moment later goes through
var ErrBusy = errors.New("The rooms are busy with another writer. Try again in a moment.")

// The rooms of this computer, kept in one file every profile and every icebath shares: the rooms and their members, the log of each, the
// replies its members owe and which icebath runs them, what the policy keeps of the log, and what is kept of the files of messages. The
// file is opened the first time it is needed and written one transaction at a time
type Store struct {
	// Settings every profile shares, whose folder holds the rooms
	config *config.Config
	// Host that tells the user when the file was set aside
	host *runner.Runner
	// Held while the file is opened or closed, and over the fields below
	mu sync.Mutex
	db *sql.DB
	// Id of this installation as the host of rooms, read from the file as it opens, and the key it signs grants with, once read
	authority string
	secret    []byte
	// The file was closed as icebath stops, and is not opened again
	closed bool
	// The file can't keep a write-ahead log where it is, warned of once
	warned bool
}

func New(cfg *config.Config, host *runner.Runner) *Store {
	return &Store{config: cfg, host: host}
}

// Where the rooms are kept, in the folder every profile shares: the file of the rooms, and beside it the files of their messages
func (s *Store) Folder() string {
	return filepath.Join(s.config.Dir(), "rooms")
}

// Id of this installation as the host of rooms, which every room made here carries as its authority
func (s *Store) Authority(ctx context.Context) (string, error) {
	if _, err := s.open(ctx); err != nil {
		return "", err
	}
	return s.self(), nil
}

// Id of this installation, once the file is open
func (s *Store) self() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authority
}

// Passes the write-ahead log into the file and closes it, for good
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.db == nil {
		return nil
	}
	db := s.db
	s.db = nil
	if _, err := db.Exec("PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Err(err).Msg("The rooms store's write-ahead log was not checkpointed on close")
	}
	return db.Close()
}

// One write transaction and the time it began, which every row it writes carries
type tx struct {
	*sql.Tx
	now time.Time
}

// The time the transaction began as the file keeps times
func (t *tx) stamp() int64 {
	return t.now.UnixMilli()
}

// Runs the change in one IMMEDIATE transaction, tried again while another writer holds the lock up to the lock wait. The change may run
// more than once, so it sets what it gives back again each time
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
			return nil
		}
		if !contended(err) {
			return plainly(s.path(), err)
		}
		if time.Since(start) >= lockWait {
			log.Warn().Dur("wait", lockWait).Msg("The rooms file stayed locked by another writer for the whole lock wait")
			return ErrBusy
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

// Runs the look on one snapshot of the file, on a connection of its own, so everything it reads is of one moment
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
	// The snapshot is let go whatever the look found, on a context that outlives the request so the connection goes back clean
	defer conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	return plainly(s.path(), look(conn))
}

// Waits 20 to 150 ms before a write tries again, less when the context ends first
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

// Failure of SQLite on the file of the rooms said so a user can act on it, by what SQLite reported. Any other failure as it is
func plainly(path string, err error) error {
	var problem *sqlite.Error
	if !errors.As(err, &problem) {
		return err
	}
	switch problem.Code() & 0xff {
	case 5, 6:
		return ErrBusy
	case 3, 8, 23:
		return fmt.Errorf("icebath can't write to the rooms, because their file %s or the folder it is in is read-only for your user. Make "+
			"them writable, then try again.", path)
	case 10:
		return fmt.Errorf("The disk that holds the rooms reported an error as their file %s was read or written. Check the disk, then try "+
			"again.", path)
	case 11, 26:
		return fmt.Errorf("The rooms file %s is damaged. Move it away, then open the rooms again. The rooms start empty.", path)
	case 13:
		return fmt.Errorf("The disk that holds the rooms is full. Free some space in %s, then try again.", filepath.Dir(path))
	case 14:
		return fmt.Errorf("icebath can't open the rooms file %s. Check that the folder %s exists and that your user can write to it.",
			path, filepath.Dir(path))
	}
	return err
}

// Path of the file of the rooms
func (s *Store) path() string {
	return filepath.Join(s.Folder(), fileName)
}

// Connections to the file of the rooms, opened the first time they are needed: the folder made owner only, a damaged file or one of
// another layout moved aside with the user told, and the file brought into the shape of the schema, one icebath of this computer at a
// time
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
		return nil, fmt.Errorf("The rooms folder %s can't be created: %s Check that your user can write there.", folder,
			strs.Sentence(err.Error()))
	}
	var db *sql.DB
	err := sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		if !locked {
			log.Warn().Str("path", path).Msg("The rooms store's first-open lock was not acquired within 5s. Opening without it, and a " +
				"damaged or incompatible file is left in place")
		} else if kind, size, err := sqlitex.Damaged(path); err != nil {
			return err
		} else if kind != "" {
			backup, err := sqlitex.Aside(path, kind)
			if err != nil {
				return fmt.Errorf("The rooms file is damaged, and it could not be moved away: %s Move %s somewhere else, then open "+
					"the rooms again.", strs.Sentence(err.Error()), path)
			}
			log.Error().Int64("bytes", size).Str("backup", backup).Msg("The rooms file was damaged, so it was moved away and the " +
				"rooms start empty")
			s.host.Tell(s.config, fmt.Sprintf("The rooms file was damaged, so it was moved to %s. The rooms start empty.", backup))
		}
		var err error
		db, err = s.connect(ctx, path)
		if _, other := errors.AsType[*sqlitex.Mismatch](err); !other {
			return err
		}
		if !locked {
			return errors.New("The rooms were made by another version of icebath, and another icebath is setting them up right now. Try " +
				"again in a moment.")
		}
		backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
		if err != nil {
			return fmt.Errorf("The rooms were made by another version of icebath, and their file could not be moved aside: %s Move %s "+
				"somewhere else, then open the rooms again.", strs.Sentence(err.Error()), path)
		}
		log.Warn().Str("backup", backup).Msg("The rooms file has another layout, so it was moved away and the rooms start empty")
		s.host.Tell(s.config, fmt.Sprintf("The rooms were made by another version of icebath, so their file was moved aside to %s. The "+
			"rooms start empty.", backup))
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

// Connection string of the file: the pragmas every connection runs, and writes that take the write lock as they begin. The path is
// escaped, so a folder of any name opens the file in it, and the error tells of a path that can't be made whole
func source(path string) (string, error) {
	pragmas := []string{fmt.Sprintf("busy_timeout(%d)", lockWait.Milliseconds()), "foreign_keys(1)", "synchronous(FULL)",
		"journal_size_limit(8388608)"}
	query := url.Values{"_pragma": pragmas, "_txlock": {"immediate"}}
	return sqlitex.URI(path, query.Encode())
}

// Opens the file and readies it; a *sqlitex.Mismatch for a file of another layout, which the caller moves aside
func (s *Store) connect(ctx context.Context, path string) (*sql.DB, error) {
	// Made owner only before SQLite first opens it, whatever the umask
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

// Readies an open file: one another program made refused and one of another layout found before anything of it changes, its journal
// set, then its shape and the id of the file of the rooms given in one transaction, so another icebath never sees them half made
func (s *Store) prepare(ctx context.Context, db *sql.DB, path string) error {
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if id != 0 && id != application {
		return fmt.Errorf("The file %s is not icebath's rooms file. Move it away, then open the rooms again.", path)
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
			Msg("Migrated the rooms file to the current layout")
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

// Whether the file the connections reach keeps a write-ahead log
func walMode(ctx context.Context, db *sql.DB) bool {
	var mode string
	return db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode) == nil && strings.EqualFold(mode, "wal")
}

// journal puts the database in write-ahead log mode, or in delete mode with a one-time warning when its file system can't support a
// write-ahead log. A database already in WAL mode is not changed, and a database that another icebath has open in delete mode stays in
// delete mode, because SQLite changes the mode only while no other connection uses the file. The caller holds the store's lock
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
		log.Debug().Str("path", path).Msg("Another icebath has the rooms file open in delete mode, so it stays in that mode")
		return nil
	}
	if !s.warned {
		s.warned = true
		log.Warn().Str("path", path).Str("mode", mode).Err(err).
			Msg("The rooms file's location does not support a write-ahead log, so it uses a slower delete journal")
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil && !contended(err) {
		return err
	}
	return nil
}

// Id of this installation as the host of rooms, made the first time the file is opened and kept in it from then on
func identify(ctx context.Context, db *sql.DB) (string, error) {
	minted := "install:" + strs.Random(16)
	if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO meta (name, value) VALUES ('authority', ?)`, minted); err != nil {
		return "", err
	}
	var authority string
	err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE name = 'authority'`).Scan(&authority)
	return authority, err
}

// What a row is read from: one row of a query, or the row a set of them stands at
type scanner interface {
	Scan(dest ...any) error
}

// Marks of an IN list of n values: ?, ?, ?
func marks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// The time a column of milliseconds holds, the zero time for none
func moment(ms sql.NullInt64) time.Time {
	if !ms.Valid {
		return time.Time{}
	}
	return time.UnixMilli(ms.Int64)
}

// Yes or no as the file keeps them, 1 or 0
func flag(yes bool) int {
	if yes {
		return 1
	}
	return 0
}

// Whether the statement changed exactly one row, the fence it was written with having held
func one(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
