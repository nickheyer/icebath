package sessions

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	mathrand "math/rand/v2"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"
	"modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/launch"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	profilehome "github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Notices shown to the user once, when the store moves the database file aside and starts a new database at the same path
const (
	otherVersionText = "Your session database was made by another version of icebath, so icebath started a new one. The old database is kept " +
		"at %s."
	damagedText = "Your session database was empty or damaged, so icebath started a new one. To see which sessions can be brought back from %s, " +
		"use Rescue in /storage."
)

const settingUpText = "The session database at %s was made by another version of icebath, and another icebath is setting it up right now. " +
	"Try again in a moment."

const movingAsideText = "The session database at %s is empty or damaged, and another icebath holds the lock under which a damaged file is " +
	"moved aside, so icebath left the file as it is and did not open it. Try again in a moment, or see what can be rescued with Rescue in " +
	"/storage."

// lostKind names, in the name of the file moved aside, a database that lost the tables that hold its history
const lostKind = "lost-history"

// schemaLease is the progress lease the open takes from the startup watchdog, since its schema work on a large file waits on the disk
const schemaLease = 10 * time.Minute

// Sentences for a database that has the store's tables without those that hold its history: the notice once the file is moved aside, and
// the refusal while it can't be moved, with why it was not moved at its end
const (
	lostText = "Your session database lost the tables that hold its history, so icebath started a new one. To see which sessions can be " +
		"brought back from %s, use Rescue in /storage."
	lostKeptText = "The session database at %s lacks %s, so icebath did not make the history tables again empty and opened nothing. %s"
)

// historyTables are the tables that hold the history of the sessions. A file that has tables of the store without one of them lost it,
// since every table is made in one transaction, and making it again empty would hide the loss
var historyTables = []string{"sessions", "messages"}

// historyLost is a file that has tables of the store but lacks one or more of historyTables
type historyLost struct {
	// missing names the history tables the file lacks
	missing []string
}

func (h *historyLost) Error() string {
	return "the session database lacks " + historyNamed(h.missing)
}

// kept returns the refusal of the file at path that is left where it is, why saying why it was not moved aside and what to do, and err
// the error that kept it there, nil when none did
func (h *historyLost) kept(path, why string, err error) error {
	return &fault.Drift{Text: fmt.Sprintf(lostKeptText, path, historyNamed(h.missing), why), Err: err}
}

// lostHistory returns the history tables that the plan says the file lacks while it has other declared tables, and nil for a file that
// has them all, or that has none of the declared tables yet, as a new file has none
func lostHistory(want *sqlitex.Schema, plan sqlitex.Plan) *historyLost {
	if len(plan.Missing) >= len(want.Tables) {
		return nil
	}
	var missing []string
	for _, table := range historyTables {
		if slices.ContainsFunc(plan.Missing, func(name string) bool { return strings.EqualFold(name, table) }) {
			missing = append(missing, table)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return &historyLost{missing: missing}
}

// tablesNamed names the tables in words: the table sessions, or the tables sessions and messages
func tablesNamed(tables []string) string {
	switch len(tables) {
	case 0:
		return "no table"
	case 1:
		return "the table " + tables[0]
	}
	return "the tables " + strings.Join(tables[:len(tables)-1], ", ") + " and " + tables[len(tables)-1]
}

// historyNamed names the history tables that a file lacks, and says that they hold its history
func historyNamed(tables []string) string {
	if len(tables) == 1 {
		return tablesNamed(tables) + ", which holds its history"
	}
	return tablesNamed(tables) + ", which hold its history"
}

// exclusively closes the database and runs fn while no read or write in this process is active, and none starts before fn returns. A
// task that rewrites or replaces the database file needs this
func (s *store) exclusively(fn func() error) error {
	s.gate.Lock()
	defer s.gate.Unlock()
	if err := s.shut(); err != nil {
		return err
	}
	return fn()
}

// shut closes the database: the readers first, then the writer connection after a passive checkpoint, which a file the store refuses
// writes to never gets, and the log then warns that the files are worth a copy. The guard on the write-ahead log goes before the writer
// closes, so a last close in this process still ends the log the way SQLite intends. A handle whose log generation is gone from the path
// first keeps that log in a capture folder, and refuses to close while the capture fails, so the handle stays open for another try. Its
// writer connection then stays open for the life of the process instead of closing, because SQLite's own checkpoint at the last close
// would write the lost frames over the file now at the path. A clean close ends the generation, and the next open records the one it
// finds. The caller holds the gate exclusively
func (s *store) shut() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	lost, err := s.settleLost()
	if err != nil {
		return err
	}
	var failed []error
	if s.reader != nil {
		failed = append(failed, s.reader.Close())
		s.reader = nil
	}
	switch {
	case s.mode != sqliteconfig.WAL, lost:
	case s.halted == nil:
		if _, err := s.db.Exec("PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
			log.Debug().Str("path", s.path).Err(err).Msg("The checkpoint of the session database at its close failed")
		}
	default:
		log.Warn().Str("path", s.path).AnErr("reason", s.halted).Msg("The session database closes without the checkpoint icebath runs " +
			"at a close, because this handle found the file damaged or replaced. Copy the database with its -wal and -shm files before " +
			"icebath starts again, then see what can be rescued with Rescue in /storage")
	}
	if err := s.guard.Release(); err != nil {
		log.Debug().Str("path", s.path).Err(err).Msg("The guard on the session database write-ahead log kept some of its locks at the close")
	}
	s.guard = nil
	if lost {
		s.keepWriter()
	} else {
		failed = append(failed, s.db.Close())
		s.wal = walGeneration{}
	}
	s.db, s.application = nil, 0
	leave(s.path)
	s.opened++
	releaseProbes(s.path)
	return errors.Join(failed...)
}

// releaseProbes closes the descriptors that the header probes keep on the database file at path, and on the files that a file put in its
// place left behind, once no store of this process has the path open, as upstream's _release_header_probes_under does for the stores it
// closed. A probe stays while another descriptor of this process holds its file, since closing it would drop every lock the process holds
// on that file. The first-open lock keeps a store from opening the file meanwhile and the repair count keeps a repair connection from
// opening it, so nothing that locks the file opens between the scan and the close; either one held leaves the probes for a later release
func releaseProbes(path string) {
	if path == "" {
		return
	}
	key := fsx.Resolved(path)
	budgets.Lock()
	b, kept := budgets.all[key]
	open := kept && b.stores > 0
	budgets.Unlock()
	if open {
		return
	}
	_ = sqlitex.FirstOpen(path, 0, func(locked bool) error {
		if !locked {
			return nil
		}
		repairOpen.Lock()
		defer repairOpen.Unlock()
		if repairOpen.paths[key] == 0 {
			probes.CloseUnder(path)
		}
		return nil
	})
}

// open returns the store's writer connection and opens the database on the first call: the writer connection, which every write of this
// process takes in turn, and the readers beside it. After the open it records what identifies the file, so a file put in its place later
// is found, and guards the write-ahead log against a close elsewhere in this process
func (s *store) open(ctx context.Context) (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db, nil
	}
	// A caller whose context ended opens nothing: the open makes the folder, the first-open lock and the file before its first statement
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := s.file()
	if err != nil {
		return nil, err
	}
	// A test binary never opens the database of this computer's user, before any folder is made or byte is read
	if err := isolated(path); err != nil {
		return nil, err
	}
	// A link at the database path that the user did not make to a file of their own is refused before anything opens through it
	if err := sqlitex.RefusePlanted(path); err != nil {
		return nil, &fault.StoreError{Kind: fault.ErrUnavailable, Text: err.Error(), Err: err}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("The folder %s for the session database can't be made: %w.", filepath.Dir(path), err)
	}
	// The folder must be writable before the first-open lock file is made in it. A read-only folder inside the settings folder is made
	// writable for its owner, and anything else is refused with the command that fixes it, instead of SQLite's own words later
	home := s.config.Dir()
	if err := writable(path, home, true); err != nil {
		return nil, err
	}
	// The store's views and triggers call SQL functions that every connection must register first
	if err := registerFunctions(); err != nil {
		return nil, fmt.Errorf("The session database could not be set up: %w.", err)
	}
	var db *sql.DB
	launch.StartupOf(ctx).Lease(schemaLease, "sessions_schema")
	// One process at a time opens a file for the first time, and moves a damaged file or a file with another layout aside
	err = sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		// The file and its logs are checked under the lock, since a check outside it can list the file just before another opener
		// moves it aside, and then call a file that is gone read-only
		if err := writable(path, home, false); err != nil {
			return err
		}
		if !locked {
			// Another opener holds the lock and may be moving a damaged file aside right now. A damaged file is refused without being
			// opened, so the process latches nothing for the path, and the next open finds the fresh file the other opener left
			kind, _, err := damagedFile(path)
			if err != nil {
				return err
			}
			if kind != "" {
				return fault.Contention(fmt.Sprintf(movingAsideText, path), nil)
			}
			log.Warn().Str("path", path).Msg("The session database's first-open lock was not taken within 5s. The store opens the file without " +
				"it and leaves a file with another layout in place")
		} else if err := s.quarantine(ctx, path); err != nil {
			return err
		}
		var err error
		db, err = s.connect(ctx, path)
		if _, other := errors.AsType[*sqlitex.Mismatch](err); other {
			if !locked {
				return fmt.Errorf(settingUpText, path)
			}
			db, err = s.replace(ctx, path, err)
		}
		if lost, gone := errors.AsType[*historyLost](err); gone {
			if !locked {
				return lost.kept(path, "Another icebath is opening it right now, so try again in a moment.", nil)
			}
			db, err = s.lostAside(ctx, path, lost)
		}
		return err
	})
	// A damaged schema catalog fails the first statement of the open, before the search index mending can see it. The process repairs
	// the file once, after a backup copy, then opens it again once, and an open that still fails gives its own error
	if err != nil && schemaMalformed(err) && claimRepair(path) {
		log.Error().Err(err).Str("path", path).Msg("The layout of the session database is damaged, so icebath repairs it once, after a " +
			"backup copy")
		if repaired, refused := s.surgery(ctx, path, true, false); refused == nil && repaired.Repaired {
			unlatch(path)
			s.halted = nil
			db, err = s.connect(ctx, path)
		}
	}
	// The open after a repair of the catalog can still find the history gone, and the file then stays where it is
	if lost, gone := errors.AsType[*historyLost](err); gone {
		err = lost.kept(path, "Repair it in /storage, or see what can be rescued with Rescue there.", nil)
	}
	if err != nil {
		return nil, translate(path, err)
	}
	reader, err := s.readers(path)
	if err != nil {
		db.Close()
		return nil, translate(path, err)
	}
	s.db, s.reader, s.path = db, reader, path
	s.holding(path)
	enroll(path)
	s.opened++
	if info, err := os.Stat(path); err == nil {
		s.dev, s.ino = identity(path, info)
	}
	s.application = applicationOf(ctx, db, path)
	// The log files the open found are the generation the handle writes into, so one removed or replaced later is found
	s.recordLog(path)
	// SQLite's own locks on the log go with any close of the file elsewhere in this process. The guard keeps the log safe from that
	guard, err := sqlitex.Hold(fsx.Resolved(path), nil)
	if err != nil {
		log.Debug().Str("path", path).Err(err).Msg("The guard on the session database write-ahead log is missing some of its locks")
	}
	s.guard = guard
	// A file opened while the server runs, such as one a restore put in place, may hold detached indexes or an unfinished backfill, which
	// the background mending then takes up. It finds nothing to do and ends when the file has neither
	s.spawn(s.mend)
	return db, nil
}

// readers opens the connections that serve the reads of the database at path, readPool of them at most, each closed after readIdle unused.
// Under a write-ahead log they open read-only, so a read never takes a lock a writer waits for, and a copy made with VACUUM INTO still
// runs on them. Under a rollback journal a read must take a lock that every commit waits for anyway, so the readers open for writing and
// refuse every change to the file: that way one of them can roll back a journal that a crashed process left, which a read-only connection
// can't. Each waits connBusy for another process's commit, and notes the structural damage it meets in the latch of the file, since a
// reader is often the only one to meet it. No reader opens beyond those open while the process is short of descriptors, as headroom
// says. The caller holds mu
func (s *store) readers(path string) (*sql.DB, error) {
	cached, err := s.caching()
	if err != nil {
		return nil, err
	}
	query := url.Values{"_pragma": append([]string{fmt.Sprintf("busy_timeout(%d)", connBusy.Milliseconds())}, cached...)}
	if s.mode == sqliteconfig.WAL {
		query.Set("mode", "ro")
	} else {
		query["_pragma"] = append(query["_pragma"], "query_only(1)")
	}
	uri, err := sqlitex.URI(path, query.Encode())
	if err != nil {
		return nil, err
	}
	connector, err := sqlite.NewConnector(uri)
	if err != nil {
		return nil, err
	}
	room := &headroom{path: path}
	db := sql.OpenDB(spare{Connector: noting{Connector: connector, path: path}, room: room})
	db.SetMaxOpenConns(readPool)
	db.SetMaxIdleConns(readPool)
	db.SetConnMaxIdleTime(readIdle)
	room.pool.Store(db)
	return db, nil
}

// headroom keeps the readers of one database file within the descriptors the process can spare. While fdRoom says the process is short of
// them, the pool opens no reader beyond those it has open, and a read waits for one of them instead, the way a read waits while every
// reader is busy: a slow read beats a process out of descriptors, which fails whatever opens a file next. A pool with no reader open
// still opens one, so a read always has a reader to wait for. Once the process has descriptors to spare again, the next read that takes a
// reader lets the pool grow to readPool again. An open of a reader that fails holds the pool the same way for readOpenRetry while it has
// readers open, so the reads wait for those instead of trying the failing open again
type headroom struct {
	path string
	// pool is the reader pool, set once it is made
	pool atomic.Pointer[sql.DB]
	// open counts the readers open now
	open atomic.Int64
	// held is set while the pool is held at the readers it has
	held atomic.Bool

	mu sync.Mutex
	// refused counts the reader opens refused since the log last said so, and logged is when it last did
	refused int64
	logged  time.Time
	// failed is when an open of a reader last failed, zero when none did
	failed time.Time
}

// readOpenRetry is how long the readers of a file open no new reader after an open of one failed. The reads wait for the readers open
// meanwhile, so a passing failure, such as a process out of descriptors for a moment, never fails every read that comes after it
const readOpenRetry = 60 * time.Second

// backingOff reports whether an open of a reader failed less than readOpenRetry before now
func (h *headroom) backingOff(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.failed.IsZero() && now.Sub(h.failed) < readOpenRetry
}

// openFailed records that an open of a reader failed at now
func (h *headroom) openFailed(now time.Time, err error) {
	h.mu.Lock()
	h.failed = now
	h.mu.Unlock()
	log.Debug().Str("path", h.path).Err(err).Msg("A reader of the session database could not open, so the readers open serve the reads " +
		"for a minute before another opens")
}

// hold holds the pool at the readers open now, so no reader opens until fit lets the pool grow again
func (h *headroom) hold() {
	if db := h.pool.Load(); db != nil {
		db.SetMaxOpenConns(int(max(h.open.Load(), 1)))
		h.held.Store(true)
	}
}

// fit holds the pool at the readers it has while room is false, and lets it grow to readPool again once room is true. It reports whether
// a new reader may open: with room always, and without it only while no reader is open. A refused open is counted, and the log says at
// most once each poolLogEvery for the file that reads wait for the open readers
func (h *headroom) fit(room bool) bool {
	db := h.pool.Load()
	if db == nil {
		return true
	}
	if room {
		if h.held.CompareAndSwap(true, false) {
			db.SetMaxOpenConns(readPool)
			db.SetMaxIdleConns(readPool)
			log.Info().Str("path", h.path).Msg("The session database opens new readers again as reads need them")
		}
		return true
	}
	open := h.open.Load()
	db.SetMaxOpenConns(int(max(open, 1)))
	h.held.Store(true)
	if open == 0 {
		return true
	}
	now := time.Now()
	h.mu.Lock()
	h.refused++
	refused := h.refused
	due := now.Sub(h.logged) >= poolLogEvery
	if due {
		h.logged, h.refused = now, 0
	}
	h.mu.Unlock()
	if due {
		log.Warn().Str("path", h.path).Int64("readers", open).Int64("refused", refused).Msg("The process is close " +
			"to its limit on open files, so the session database opens no more readers and reads wait for the open ones. Something in " +
			"the process holds many files open, or the limit is low. The log says this at most once a minute for the file")
	}
	return false
}

// closed counts a reader that closed, and while the pool is held, holds it at the readers left, so the pool never opens one to replace it
// while the process is short of descriptors
func (h *headroom) closed() {
	open := h.open.Add(-1)
	if db := h.pool.Load(); db != nil && h.held.Load() {
		db.SetMaxOpenConns(int(max(open, 1)))
	}
}

// spare opens the reader connections of one database file through the connector it wraps, as long as the process can spare a
// descriptor for each, as headroom says
type spare struct {
	driver.Connector
	room *headroom
}

// Connect opens one reader. When the process is short of descriptors, or an open of a reader failed less than readOpenRetry ago, and the
// pool has readers open, it refuses with driver.ErrBadConn, which the pool answers by trying again, and the try then waits for an open
// reader under the limit the pool is held at
func (c spare) Connect(ctx context.Context) (driver.Conn, error) {
	// After a failed open the reads wait for the readers open, and no reader opens until readOpenRetry passes
	if c.room.backingOff(time.Now()) && c.room.open.Load() > 0 {
		c.room.hold()
		return nil, driver.ErrBadConn
	}
	if !c.room.fit(fdRoom()) {
		return nil, driver.ErrBadConn
	}
	opened, err := c.Connector.Connect(ctx)
	if err != nil {
		c.room.openFailed(time.Now(), err)
		// With readers open the read waits for one of them. With none open the failure is the read's own
		if c.room.open.Load() > 0 {
			c.room.hold()
			return nil, driver.ErrBadConn
		}
		return nil, err
	}
	conn, ok := opened.(readerConn)
	if !ok {
		opened.Close()
		return nil, fmt.Errorf("The SQLite driver opened a reader of the session database at %s without the methods a reader needs, so "+
			"icebath can't read the database. Reinstall icebath.", c.room.path)
	}
	c.room.open.Add(1)
	return &spareConn{readerConn: conn, room: c.room}, nil
}

// spareConn is one reader connection that headroom counts while it is open
type spareConn struct {
	readerConn
	room *headroom
}

func (c *spareConn) Close() error {
	err := c.readerConn.Close()
	c.room.closed()
	return err
}

// ResetSession readies the reader for its next read. While the pool is held and no failed open of a reader is younger than readOpenRetry,
// it looks whether the process has descriptors to spare again, which lets the pool grow
func (c *spareConn) ResetSession(ctx context.Context) error {
	if c.room.held.Load() && !c.room.backingOff(time.Now()) {
		c.room.fit(fdRoom())
	}
	return c.readerConn.ResetSession(ctx)
}

// applicationOf returns the application id of the database at path: the one in its header on disk, or the connection's when the
// write-ahead log has yet to bring it into the file. Zero when neither tells
func applicationOf(ctx context.Context, db *sql.DB, path string) uint32 {
	if id, ok := probes.ApplicationID(path); ok && id != 0 {
		return id
	}
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return 0
	}
	// SQLite reads the id back as a signed 32-bit number, and the header keeps the same bits
	return uint32(int32(id))
}

// writtenText returns the text under the key verbatim from the settings, with every ${NAME} unexpanded and surrounding spaces trimmed.
// Store messages quote this text and never the expanded value
func (s *store) writtenText(key string) string {
	return strings.TrimSpace(cast.ToString(s.config.Written(key)))
}

// file returns the database file path from the settings, with a leading ~ expanded. A path that is not absolute is refused, because the
// store never resolves a path against the current working folder
func (s *store) file() (string, error) {
	path := fsx.ExpandHome(strings.TrimSpace(s.config.GetString(sqliteconfig.Path)))
	switch {
	case path == "":
		return "", errors.New("No file is set for the session database. Set Database file in /settings under Session storage › SQLite.")
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("Database file in /settings under Session storage › SQLite is %s, which is not a full path. Write it starting with / "+
			"or ~.", s.writtenText(sqliteconfig.Path))
	}
	return filepath.Clean(path), nil
}

// liveConfig returns the config folder the system keeps for the account this process runs as, worked out from the account itself and
// not from the variables of the process, which a test sets for itself. Empty when the system names no home folder for the account
var liveConfig = sync.OnceValue(func() string {
	account, err := user.Current()
	if err != nil || account.HomeDir == "" {
		return ""
	}
	switch runtime.GOOS {
	case "windows":
		return filepath.Join(account.HomeDir, "AppData", "Roaming")
	case "darwin", "ios":
		return filepath.Join(account.HomeDir, "Library", "Application Support")
	}
	return filepath.Join(account.HomeDir, ".config")
})

// startHome is the settings folder ICEBATH_HOME named when the process started, with ~ expanded, before any test set the variable for
// itself. Empty when it named none or named a folder that is not a full path
var startHome = func() string {
	dir := fsx.ExpandHome(strings.TrimSpace(os.Getenv(profilehome.Variable)))
	if !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Clean(dir)
}()

// isolated refuses, in a test binary, a database path inside a folder of icebath settings in the account's own config folder: the
// default one, or one with a suffix after its name for another install, and a path inside the settings folder ICEBATH_HOME named when the
// tests started. A test that resolves its database there would write to the sessions of the person who runs the tests, so it must use a
// temporary settings folder. Any other program, and any other path, passes
func isolated(path string) error {
	if !testing.Testing() {
		return nil
	}
	// The settings folder the person running the tests named for their own icebath is theirs as much as the default one
	if startHome != "" && fsx.Within(fsx.Resolved(path), fsx.Resolved(startHome)) {
		return fmt.Errorf("A test asked for the session database at %s, which is in the icebath settings folder %s that %s named when "+
			"the tests started, so the database was not opened. Give the test a temporary settings folder.", path, startHome,
			profilehome.Variable)
	}
	config := liveConfig()
	if config == "" {
		return nil
	}
	rel, err := filepath.Rel(fsx.Resolved(config), fsx.Resolved(path))
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return nil
	}
	if folder, _, _ := strings.Cut(rel, string(filepath.Separator)); !strings.HasPrefix(folder, profilehome.Name) {
		return nil
	}
	return fmt.Errorf("A test asked for the session database at %s, which is in the icebath settings folder of this computer's user under "+
		"%s, so the database was not opened. Give the test a temporary settings folder.", path, config)
}

// inUse reports whether the path is the database file that the settings name and the store keeps open
func (s *store) inUse(path string) bool {
	file, err := s.file()
	return err == nil && file == filepath.Clean(path)
}

// connect opens the writer connection to the file and readies the file. The open is refused first while any process holds a write-ahead
// log of the file that the path no longer names, before SQLite can start a second log beside it. The file is made owner-only before
// SQLite first opens it
func (s *store) connect(ctx context.Context, path string) (*sql.DB, error) {
	launch.StartupOf(ctx).Lease(schemaLease, "sessions_schema")
	if err := refuseHeldLog(path); err != nil {
		return nil, err
	}
	if err := secure(path, true); err != nil {
		return nil, err
	}
	dsn, err := s.dsn(path, connBusy)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection writes, so the writes of this process take turns for it, and a write that gives up waiting names the write that holds
	// it. The connection stays open as long as the store has the file, and keeps SQLite's locks and the guard on its descriptors
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := s.init(ctx, db, path); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// replace moves a file with another layout aside, tells the user where it went, and starts a new database at the same path
func (s *store) replace(ctx context.Context, path string, cause error) (*sql.DB, error) {
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
	if err != nil {
		return nil, fmt.Errorf("The session database at %s was made by another version of icebath, and it could not be moved aside: %s Move it "+
			"somewhere else, then start icebath again.", path, strs.Sentence(err.Error()))
	}
	log.Warn().Str("backup", backup).AnErr("reason", cause).
		Msg("The session database has another layout, so it was moved aside and a new one started")
	// The damage the process found in the file moved aside is no fact about the new file at the path
	unlatch(path)
	s.registry.Tell(fmt.Sprintf(otherVersionText, backup))
	return s.connect(ctx, path)
}

// lostAside moves a file that lost the tables that hold its history aside, tells the user where it went, and starts a new database at the
// same path, so the file is kept whole for a rescue and nothing makes those tables again empty in it. A connection that has the file open
// would go on writing the moved file while the new database starts at the path, so the move first takes the file alone, waiting for
// nobody, and a connection found holding it leaves the file in place with a refusal
func (s *store) lostAside(ctx context.Context, path string, lost *historyLost) (*sql.DB, error) {
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	_, release, err := exclusiveRepair(ctx, path)
	if err != nil {
		return nil, lost.kept(path, "Another connection has it open, so it was not moved aside. Quit the other icebath terminals and "+
			"servers, then start icebath again.", err)
	}
	release()
	backup, err := sqlitex.Aside(path, lostKind)
	if err != nil {
		return nil, lost.kept(path, "It could not be moved aside: "+strs.Sentence(err.Error())+" Move it somewhere else, then start icebath "+
			"again.", err)
	}
	log.Error().Strs("missing", lost.missing).Str("backup", backup).Msg("The session database had lost the tables that hold its history, " +
		"so it was moved aside and a new one started")
	// The damage the process found in the file moved aside is no fact about the new file at the path
	unlatch(path)
	s.registry.Tell(fmt.Sprintf(lostText, backup))
	return s.connect(ctx, path)
}

// whole returns the pragma that sets the whole number the settings give under key, raised to least when least is set, and false while
// the setting is empty
func (s *store) whole(key, pragma string, least *int) (string, bool, error) {
	text := strings.TrimSpace(s.config.GetString(key))
	if text == "" {
		return "", false, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		_, setting, _ := s.config.Setting(key)
		return "", false, fmt.Errorf("%s takes a whole number, not %q.", setting.Title, s.writtenText(key))
	}
	if least != nil {
		n = max(n, *least)
	}
	return fmt.Sprintf("%s(%d)", pragma, n), true, nil
}

// caching returns the pragmas from the settings that every connection runs, the readers too: the page cache, the memory map and where
// temporary tables go
func (s *store) caching() ([]string, error) {
	var pragmas []string
	zero := 0
	for _, set := range []struct {
		key, pragma string
		least       *int
	}{{sqliteconfig.CacheSize, "cache_size", nil}, {sqliteconfig.MmapSize, "mmap_size", &zero}} {
		pragma, ok, err := s.whole(set.key, set.pragma, set.least)
		if err != nil {
			return nil, err
		}
		if ok {
			pragmas = append(pragmas, pragma)
		}
	}
	if store := s.config.GetString(sqliteconfig.TempStore); store != "" {
		pragmas = append(pragmas, "temp_store("+store+")")
	}
	return pragmas, nil
}

// dsn returns the connection string of the writer connection: the pragmas every connection runs, those of the log and of syncing to disk,
// and writes that take the write lock when they begin. The path is escaped, so a folder with a ? or a # in its name opens the right file
func (s *store) dsn(path string, busy time.Duration) (string, error) {
	pragmas := []string{fmt.Sprintf("busy_timeout(%d)", busy.Milliseconds()), "foreign_keys(1)"}
	cached, err := s.caching()
	if err != nil {
		return "", err
	}
	pragmas = append(pragmas, cached...)
	for _, set := range [][2]string{{sqliteconfig.WALAutocheckpoint, "wal_autocheckpoint"}, {sqliteconfig.JournalSizeLimit, "journal_size_limit"}} {
		pragma, ok, err := s.whole(set[0], set[1], nil)
		if err != nil {
			return "", err
		}
		if ok {
			pragmas = append(pragmas, pragma)
		}
	}
	if level := strings.ToUpper(s.config.GetString(sqliteconfig.Synchronous)); level != "" {
		if runtime.GOOS == "darwin" && level != "FULL" && level != "EXTRA" {
			log.Warn().Str("synchronous", level).Msg("Refusing the configured synchronous level on macOS and keeping FULL. Darwin's fsync() " +
				"does not guarantee write ordering, so a lower level readmits the half-written btree pages that FULL prevents.")
		} else {
			pragmas = append(pragmas, "synchronous("+level+")")
		}
	}
	query := url.Values{"_pragma": pragmas, "_txlock": {"immediate"}}
	return sqlitex.URI(path, query.Encode())
}

// init sets the journal mode, schema, search indexes and the file's generation stamp, and waits out another opener's write lock for as
// long as a write would, pausing a jittered while between tries that never runs past that patience. A context that ends stops the wait
func (s *store) init(ctx context.Context, db *sql.DB, path string) error {
	deadline := time.Now().Add(writePatience)
	for {
		err := s.prepare(ctx, db, path)
		if err == nil || !locked(err) {
			return err
		}
		left := time.Until(deadline)
		if left <= 0 {
			log.Warn().Str("path", path).Str("holders", describeHolders(lockHolders(path))).
				Msg("Session database write lock unavailable at open")
			return err
		}
		timer := time.NewTimer(min(time.Duration(250+mathrand.IntN(750))*time.Millisecond, left))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// prepare readies the file. It first checks that the file has the store's layout before changing anything, then sets the journal mode,
// and then makes the shape, tables and search indexes in one transaction, so another process never sees them half made. A file that the
// transaction would leave as it is gets none, so its open takes no write lock. For a file with another layout, prepare returns a
// *sqlitex.Mismatch, and for a file that has tables of the store without those that hold its history, a *historyLost, both before it
// writes anything
func (s *store) prepare(ctx context.Context, db *sql.DB, path string) error {
	keys := s.indexedKeys()
	want, err := declare(ctx, keys...)
	if err != nil {
		return err
	}
	inspected, err := sqlitex.Inspect(ctx, db, want)
	if err != nil {
		return err
	}
	if lost := lostHistory(want, inspected); lost != nil {
		return lost
	}
	mode, err := s.journal(ctx, db, path)
	if err != nil {
		return err
	}
	s.mode = mode
	if err := secure(path, false); err != nil {
		return err
	}
	cjk := s.config.GetBool(sqliteconfig.CJKFTS)
	// Search indexes detached after damage are made again at open, only while no other process holds the file and under the rebuild lock.
	// Both are settled before the write begins, and the write then decides again from what the file says
	b, release, admitted := s.staleAtOpen(ctx, db, path)
	defer release()
	// A file the open would leave as it is gets no write, so its open never waits behind another process's write
	quiet, stale, err := settled(ctx, db, want, inspected, cjk, admitted || b.found)
	if err != nil {
		return err
	}
	if quiet {
		s.trigram.Store(cjk)
		s.bigram.Store(cjk)
		s.stale.Store(stale)
		return stamp(ctx, db)
	}
	rebuilt := false
	var deferred *deferral
	err = s.once(ctx, db, func(tx *sql.Tx) error {
		plan, err := additive(ctx, tx, want, keys)
		if err != nil {
			return err
		}
		if len(plan.Added)+len(plan.Dropped) > 0 {
			remade := make([]string, len(plan.Dropped))
			for i, o := range plan.Dropped {
				remade[i] = o.Name
			}
			log.Info().Str("path", path).Strs("added", plan.Added).Strs("remade", remade).
				Msg("Brought the session database into the current layout")
		}
		if _, stale, err = meta(ctx, tx, staleKey); err != nil {
			return err
		}
		rebuilt, deferred = false, nil
		switch {
		case stale && admitted:
			// The indexes go whole, and searchable makes them again with their triggers and backfills over the stored messages
			for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
				if err := i.drop(ctx, tx); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key IN (?, ?)`, staleKey, deferralKey); err != nil {
				return err
			}
			stale, rebuilt = false, true
		case stale && b.found:
			record, err := recordDeferral(ctx, tx, b, now())
			if err != nil {
				return err
			}
			deferred = &record
		}
		return searchable(ctx, tx, plan, cjk, stale)
	})
	if err != nil {
		return err
	}
	switch {
	case rebuilt:
		log.Warn().Str("path", path).Msg("Made the detached session search index again at open and restored its triggers. It fills from the " +
			"stored messages in the background")
	case deferred != nil && len(b.holders) > 0:
		tellDeferral(*deferred, b.holders)
	}
	s.trigram.Store(cjk)
	s.bigram.Store(cjk)
	s.stale.Store(stale)
	return stamp(ctx, db)
}

// additive brings the file the transaction writes to into the declared layout as far as its tables go, the one catch-up that the open, the
// declarative repair and a browse all run: a search index whose declared definition changed is taken out as trash, the reconcile adds the
// columns the file lacks and drops the objects that differ, the table fragments make the tables, indexes, triggers and views it lacks, the
// key indexes of keys follow, and the stored messages are counted again when a trigger that counts them was missing. The search indexes
// are left to searchable. It returns the plan of the reconcile, and a *sqlitex.Mismatch for a file of another layout
func additive(ctx context.Context, tx querier, want *sqlitex.Schema, keys []string) (sqlitex.Plan, error) {
	// A search index whose declared definition changed is taken out as trash first, so the reconcile never drops a large index while it
	// holds the write lock
	if err := trashChanged(ctx, tx, want); err != nil {
		return sqlitex.Plan{}, err
	}
	plan, err := sqlitex.Reconcile(ctx, tx, want)
	if err != nil {
		return plan, err
	}
	// Messages stored while a trigger that counts them was missing are counted again once the table fragments make the triggers
	var counting int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name IN (?, ?, ?)`, storedInsert, storedDelete,
		storedMove).Scan(&counting); err != nil {
		return plan, err
	}
	for _, ddl := range tableFragments {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return plan, err
		}
	}
	// The key indexes follow the tables, because the reconcile drops an index the file has and never makes one it lacks
	for _, ddl := range keyIndexes(keys...) {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return plan, err
		}
	}
	if counting < 3 {
		if _, err := tx.ExecContext(ctx, recountStored); err != nil {
			return plan, err
		}
	}
	return plan, nil
}

// settled reports, from reads alone, whether the open would leave the file as it is: the reconcile has nothing to add or drop and every
// declared table is there, every declared index, trigger, view and index table is there, except the trigram and bigram indexes while the
// settings leave them off and the triggers of detached indexes, which are gone, no index has data tables left without it, no backfill
// marker of an index that is off remains, and detached indexes neither get rebuilt now nor get a deferral recorded, which rebuilding
// says. It also returns whether the indexes are detached
func settled(ctx context.Context, db *sql.DB, want *sqlitex.Schema, plan sqlitex.Plan, cjk, rebuilding bool) (bool, bool, error) {
	_, stale, err := meta(ctx, db, staleKey)
	if err != nil {
		// A file without its tables yet gets them in the write
		return false, false, nil
	}
	if stale && rebuilding || len(plan.Missing)+len(plan.Added)+len(plan.Dropped) > 0 {
		return false, stale, nil
	}
	have, err := sqlitex.Read(ctx, db)
	if err != nil {
		return false, stale, err
	}
	indexes := []index{wordIndex, trigramIndex, bigramIndex}
	for name := range want.Objects {
		expected := true
		for _, i := range indexes {
			off := slices.Contains(eastAsian, i) && !cjk
			if i.owns(name) && (off || stale && slices.Contains(i.triggerNames(), name)) {
				expected = false
			}
		}
		if _, there := have.Objects[name]; there != expected {
			return false, stale, nil
		}
	}
	for _, i := range indexes {
		for _, suffix := range shadowSuffixes {
			if _, left := have.Tables[i.table+"_"+suffix]; left {
				return false, stale, nil
			}
		}
		if !slices.Contains(eastAsian, i) || cjk {
			continue
		}
		for _, key := range []string{i.prefix + "_high_water", i.prefix + "_progress"} {
			if _, kept, err := meta(ctx, db, key); err != nil || kept {
				return false, stale, err
			}
		}
	}
	return true, stale, nil
}

// driftReason tells, from reads alone, why the file the querier reaches is not of the store's declared layout: each declared table or
// column it lacks, or why it can't be made so in place. It returns an empty reason for a file of the layout, and an error only for a read
// that failed. A browse of another store's file asks it before trusting what the file says
func driftReason(ctx context.Context, q querier) (string, error) {
	reason, _, err := declaredDrift(ctx, q)
	return reason, err
}

// declaredDrift is driftReason that also reports whether the reason is another layout, which adding tables and columns can't mend
func declaredDrift(ctx context.Context, q querier) (string, bool, error) {
	want, err := declare(ctx)
	if err != nil {
		return "", false, err
	}
	plan, err := sqlitex.Inspect(ctx, q, want)
	if mismatch, other := errors.AsType[*sqlitex.Mismatch](err); other {
		return strings.Join(mismatch.Reasons, ", and "), true, nil
	}
	if err != nil {
		return "", false, err
	}
	var reasons []string
	for _, table := range plan.Missing {
		reasons = append(reasons, "the table "+table+" is missing")
	}
	for _, column := range plan.Added {
		reasons = append(reasons, "the column "+column+" is missing")
	}
	return strings.Join(reasons, ", and "), false, nil
}

// staleAtOpen settles, before the open writes, what it does with search indexes the file says are detached: the other processes that
// hold the file, which defer the rebuild, and otherwise the rebuild lock, which the open waits for and holds until its write is over. It
// returns the release, which does nothing when the lock was not taken, and whether the lock is held. A file whose indexes are attached,
// or that has no tables yet, needs neither
func (s *store) staleAtOpen(ctx context.Context, db *sql.DB, path string) (blockage, func(), bool) {
	if _, stale, err := meta(ctx, db, staleKey); err != nil || !stale {
		return blockage{}, func() {}, false
	}
	b := s.blockers(ctx, db, path)
	if len(b.holders) > 0 {
		return b, func() {}, false
	}
	release, held := admission(ctx, path, rebuildWait)
	if !held {
		log.Warn().Str("path", path).Msg("The rebuild of the detached session search index waits, because another process holds the rebuild " +
			"lock. Writes go on, and searches scan the messages")
	}
	return b, release, held
}

// searchable makes the search indexes that the settings enable. It first drops the data tables that a rescue left without their index
// table, for every index, enabled or not, so making the index again never fails on them. When the reconcile dropped the view, table or
// trigger for an index, the whole index is dropped and made again, and so is an attached index that lacks a trigger, because it missed
// what was written while the trigger was gone. An index made over stored messages also backfills them in the same transaction, so its
// triggers and the backfill never index one message twice. The trigram and bigram indexes are dropped while they are off. While the
// indexes are detached after damage, no triggers are made until a rebuild makes them again
func searchable(ctx context.Context, tx *sql.Tx, plan sqlitex.Plan, cjk, stale bool) error {
	if _, err := dropOrphanShadows(ctx, tx, wordIndex.table, trigramIndex.table, bigramIndex.table); err != nil {
		return err
	}
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		off := slices.Contains(eastAsian, i) && !cjk
		if off || slices.ContainsFunc(plan.Dropped, func(o sqlitex.Object) bool { return i.owns(o.Name) }) {
			if err := i.drop(ctx, tx); err != nil {
				return err
			}
		}
		if off {
			if _, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key IN (?, ?)`, i.prefix+"_high_water", i.prefix+"_progress"); err != nil {
				return err
			}
			continue
		}
		var present int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, i.table).Scan(&present); err != nil {
			return err
		}
		if present > 0 && !stale {
			names := i.triggerNames()
			var triggers int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name IN (`+marks(len(names))+`)`,
				strings2any(names)...).Scan(&triggers); err != nil {
				return err
			}
			if triggers < len(names) {
				log.Warn().Str("index", i.table).Msg("The session search index lacked a trigger that keeps it in step, so it missed what was " +
					"written meanwhile. The store makes it again from the stored messages")
				if err := i.drop(ctx, tx); err != nil {
					return err
				}
				present = 0
			}
		}
		if present == 0 {
			if err := seed(ctx, tx, i.prefix); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, i.body); err != nil {
			return err
		}
		if stale {
			// Detached indexes keep no trigger, so nothing writes into them until a rebuild makes them whole again
			for _, trigger := range i.triggerNames() {
				if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+trigger); err != nil {
					return err
				}
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, i.triggers); err != nil {
			return err
		}
	}
	return nil
}

// stamp makes sure the file has a generation, which the first opener mints, and an application id in its header derived from that
// generation, so a copy of the file can be distinguished from the original. A stamp that fails never fails the open: the file stays
// unstamped until a later open stamps it
func stamp(ctx context.Context, db *sql.DB) error {
	// The generation is read first, so the open of a stamped file writes nothing
	var generation string
	err := db.QueryRowContext(ctx, `SELECT value FROM state_meta WHERE key = 'db_file_generation'`).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err = db.ExecContext(ctx, `INSERT OR IGNORE INTO state_meta (key, value) VALUES ('db_file_generation', ?)`, rand.Text()); err == nil {
			err = db.QueryRowContext(ctx, `SELECT value FROM state_meta WHERE key = 'db_file_generation'`).Scan(&generation)
		}
	}
	var application int64
	if err == nil {
		err = db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&application)
	}
	if err != nil {
		// A sibling that holds the write lock, or any other failure of the stamp, leaves the file unstamped for this open: the open goes on,
		// the store records an application id of zero, which tells nothing about a copy, and a later open stamps the file
		log.Debug().Err(err).Msg("Session database generation stamp skipped")
		return nil
	}
	if application == 0 {
		sum := hex.EncodeToString([]byte(generation))
		id, _ := strconv.ParseInt(sum[:8], 16, 64)
		if id &= 0x7FFFFFFF; id == 0 {
			id = 1
		}
		if _, err := db.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id=%d", id)); err != nil {
			log.Debug().Err(err).Msg("Session database generation stamp skipped")
		}
	}
	// A passive checkpoint brings the stamp out of the write-ahead log into the file header, where a copy written over the file shows it.
	// It waits for nobody, and a file without a log has nothing to bring
	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Err(err).Msg("The checkpoint after the session database generation stamp failed")
	}
	return nil
}

// quarantine moves an empty or damaged file aside, so icebath starts on a fresh database instead of failing every open, and tells the user
func (s *store) quarantine(ctx context.Context, path string) error {
	kind, size, err := damagedFile(path)
	if err != nil || kind == "" {
		return err
	}
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	backup, err := sqlitex.Aside(path, kind)
	if err != nil {
		return fmt.Errorf("The session database at %s is empty or damaged, and it could not be moved aside: %s Use Rescue in "+
			"/storage to bring old sessions back.", path, strs.Sentence(err.Error()))
	}
	log.Error().Int64("bytes", size).Str("backup", backup).
		Msg("The session database was empty or damaged, so it was moved aside and a fresh one started")
	// The damage the process found in the file moved aside is no fact about the fresh file at the path
	unlatch(path)
	s.registry.Tell(fmt.Sprintf(damagedText, backup))
	return nil
}

// damagedFile tells how the database file at path is damaged as sqlitex.Damaged does, but reads it through the header probes, so the read
// never closes a descriptor on a file that a connection of this process holds: that close would drop every lock the process holds on the
// file, which upstream's _preopen_header guards against. Anything at the path other than a regular file, and a file the probe can't read,
// is left to SQLite, which reports it in its own words when it opens the path
func damagedFile(path string) (string, int64, error) {
	const magic, chunk = "SQLite format 3\x00", 64 << 10
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, nil
	}
	header, ok := probes.Read(path, 0, len(magic))
	switch {
	case !ok, string(header) == magic:
		return "", info.Size(), nil
	case info.Size() == 0 && !journalLeft(path):
		// SQLite starts a new database in an empty file that no journal belongs to
		return "", 0, nil
	}
	for at := int64(0); ; {
		read, ok := probes.Read(path, at, chunk)
		switch {
		case !ok, strings.Trim(string(read), "\x00") != "":
			return sqlitex.NotADatabase, info.Size(), nil
		case len(read) < chunk:
			return sqlitex.Zeroed, info.Size(), nil
		}
		at += int64(len(read))
	}
}

// journalLeft reports whether a write-ahead log or a rollback journal with content is left beside the database file at path
func journalLeft(path string) bool {
	for _, journal := range []string{"-wal", "-journal"} {
		if info, err := os.Stat(path + journal); err == nil && info.Size() > 0 {
			return true
		}
	}
	return false
}

// secure makes the database files owner-only regardless of the umask. With create set, it creates the main file that way before SQLite
// opens it, and only a new file gets a descriptor, because closing a descriptor on a file SQLite has open drops every lock SQLite holds
// on it. It then tightens the permissions on the main file and its logs without opening them. A link at a log, and a link at the main file
// that the user did not make to a file of their own, are refused, so SQLite never follows them
func secure(path string, create bool) error {
	if create {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|createFlags, 0o600)
		switch {
		case err == nil:
			f.Close()
		case errors.Is(err, syscall.EISDIR):
			// A folder at the path holds no rows, and SQLite reports it in its own words
			return nil
		case !errors.Is(err, fs.ErrExist):
			return err
		}
	}
	for _, target := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Lstat(target)
		if err != nil {
			continue
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			// A store moved to other storage and linked back keeps the mode its owner gave the target
			if target == path && sqlitex.OwnLink(path, info) {
				continue
			}
			return &sqlitex.Planted{Path: target}
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() == 0o600 {
			continue
		}
		if err := sqlitex.ChmodPinned(target, 0o600); err != nil {
			return err
		}
	}
	return nil
}
