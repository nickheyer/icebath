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

	"github.com/lotekrelay/icebath/v2/internal/launch"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	profilehome "github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Notices shown once when moving a database file aside and opening a fresh one.
const (
	otherVersionText = "Your session database was created by another version of icebath, so a new one was started. The previous database " +
		"was moved to %s."
	damagedText = "Your session database was empty or damaged, so a new one was started. Check which sessions can be recovered from %s " +
		"with /storage rescue."
)

const settingUpText = "The session database at %s was created by another version of icebath, and another instance is initializing it. " +
	"Try again in a moment."

const movingAsideText = "The session database at %s is empty or damaged, and another instance owns the lock required to quarantine it, so " +
	"icebath left the file untouched. Try again in a moment, or check /storage rescue."

// lostKind suffixes quarantined database files missing their history tables.
const lostKind = "lost-history"

// schemaLease extends the startup watchdog during schema work on large files.
const schemaLease = 10 * time.Minute

// Messages for databases that contain store tables without history tables.
const (
	lostText = "Your session database lost its history tables, so a new one was started. Check which sessions can be recovered from %s " +
		"with /storage rescue."
	lostKeptText = "The session database at %s is missing %s, so icebath refused to recreate empty history tables and did not open it. %s"
)

// historyTables lists required session history tables. Any missing table indicates truncation or partial restore rather than a new file.
var historyTables = []string{"sessions", "messages"}

// historyLost indicates a database with store tables that is missing one or more historyTables.
type historyLost struct {
	// missing lists the absent history table names.
	missing []string
}

func (h *historyLost) Error() string {
	return "the session database is missing " + historyNamed(h.missing)
}

// kept returns a Drift error describing why the file at path could not be quarantined.
func (h *historyLost) kept(path, why string, err error) error {
	return &fault.Drift{Text: fmt.Sprintf(lostKeptText, path, historyNamed(h.missing), why), Err: err}
}

// lostHistory returns missing history tables when other store tables exist, or nil for complete or empty schemas.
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

// tablesNamed formats table names as a phrase ("the table sessions" or "the tables sessions and messages").
func tablesNamed(tables []string) string {
	switch len(tables) {
	case 0:
		return "no table"
	case 1:
		return "the table " + tables[0]
	}
	return "the tables " + strings.Join(tables[:len(tables)-1], ", ") + " and " + tables[len(tables)-1]
}

// historyNamed formats missing history table names for Drift messages.
func historyNamed(tables []string) string {
	if len(tables) == 1 {
		return tablesNamed(tables) + ", which holds its history"
	}
	return tablesNamed(tables) + ", which hold its history"
}

// exclusively closes the database and runs fn while no reads or writes in this process are active.
func (s *store) exclusively(fn func() error) error {
	s.gate.Lock()
	defer s.gate.Unlock()
	if err := s.shut(); err != nil {
		return err
	}
	return fn()
}

// shut closes reader connections, passively checkpoints the writer unless halted, and releases the WAL guard.
// If the WAL generation disappeared from disk, it captures the orphaned log before closing and leaves the writer open on failure.
// Caller must own mu exclusively.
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
			log.Debug().Str("path", s.path).Err(err).Msg("Session database close checkpoint failed")
		}
	default:
		log.Warn().Str("path", s.path).AnErr("reason", s.halted).Msg("Closing session database without checkpoint because the file " +
			"was damaged or replaced. Copy the database with its -wal and -shm files before restarting, then check /storage rescue")
	}
	if err := s.guard.Release(); err != nil {
		log.Debug().Str("path", s.path).Err(err).Msg("Session database WAL guard retained locks on close")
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

// releaseProbes closes header probe descriptors on path and its replacements once no store in this process still opens path.
// Active first-open locks or repair operations defer closing so descriptors owned by other process locks are not dropped.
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
			// A file tool that read the database or a sidecar left a descriptor parked on it, which would keep a removed file alive.
			sqlitex.ReleaseRegular(path)
		}
		return nil
	})
}

// open returns the store's writer connection, initializing the database, reader pool, WAL generation tracking, and guard on first call.
// After a failed open, uses inside the backoff get the failure at once and the first use after it tries again. Open failures match
// sessions.ErrUnopened, so writers hold their rows for a later attempt instead of setting them aside.
func (s *store) open(ctx context.Context) (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db, nil
	}
	// Bail out before creating directories or files if the context is already cancelled.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := s.file()
	if err != nil {
		return nil, sessions.Unopened(err)
	}
	// Reject live user settings paths from test binaries before creating directories.
	if err := isolated(path); err != nil {
		return nil, err
	}
	if err := s.opening.held(path, time.Now()); err != nil {
		return nil, sessions.Unopened(err)
	}
	db, err := s.first(ctx, path)
	s.noteOpen(path, err)
	if err != nil {
		return nil, sessions.Unopened(err)
	}
	return db, nil
}

// first opens the database at path for the first time in this handle. Caller must own mu.
func (s *store) first(ctx context.Context, path string) (*sql.DB, error) {
	// Reject untrusted symlinks before opening.
	if err := sqlitex.RefusePlanted(path); err != nil {
		return nil, &fault.StoreError{Kind: fault.ErrUnavailable, Text: err.Error(), Err: err}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("Cannot create directory %s for session database: %w.", filepath.Dir(path), err)
	}
	// Ensuring the parent directory is writable before creating the first-open lock file.
	home := s.config.Dir()
	if err := writable(path, home, true); err != nil {
		return nil, err
	}
	// Views and triggers depend on registered SQL functions.
	if err := registerFunctions(); err != nil {
		return nil, fmt.Errorf("Cannot initialize session database: %w.", err)
	}
	var db *sql.DB
	launch.StartupOf(ctx).Lease(schemaLease, "sessions_schema")
	// Serialize first-open initialization across processes to safely quarantine damaged or incompatible files.
	err := sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		// Inspect file permissions and logs under the first-open lock to avoid racing a concurrent quarantine.
		if err := writable(path, home, false); err != nil {
			return err
		}
		if !locked {
			// Another process owns the first-open lock. Avoid latching damage so the next open sees the fresh file.
			kind, _, err := damagedFile(path)
			if err != nil {
				return err
			}
			if kind != "" {
				return fault.Contention(fmt.Sprintf(movingAsideText, path), nil)
			}
			log.Warn().Str("path", path).Msg("Timed out waiting 5s for session database first-open lock, opening without quarantining mismatched schemas")
		} else if err := s.quarantine(ctx, path); err != nil {
			return err
		}
		var err error
		db, err = s.connect(ctx, path)
		// Without the lock another instance is setting the file up, which is contention and not a failure of the file.
		if _, other := errors.AsType[*sqlitex.Mismatch](err); other {
			if !locked {
				return fault.Contention(fmt.Sprintf(settingUpText, path), err)
			}
			db, err = s.replace(ctx, path, err)
		}
		if lost, gone := errors.AsType[*historyLost](err); gone {
			if !locked {
				return lost.kept(path, "Another icebath is opening it right now, so try again in a moment.", fault.ErrContention)
			}
			db, err = s.lostAside(ctx, path, lost)
		}
		return err
	})
	// Corrupt schema catalogs fail on the first statement, so attempt one backup-and-repair recovery.
	if err != nil && schemaMalformed(err) && claimRepair(path) {
		log.Error().Err(err).Str("path", path).Msg("Session database schema is corrupt, attempting one-time backup and repair")
		if repaired, refused := s.surgery(ctx, path, true, false); refused == nil && repaired.Repaired {
			unlatch(path)
			s.halted = nil
			db, err = s.connect(ctx, path)
		}
	}
	// Reopening after catalog repair can still reveal missing history tables.
	if lost, gone := errors.AsType[*historyLost](err); gone {
		err = lost.kept(path, "Repair it with /storage repair, or see what can be rescued with /storage rescue.", nil)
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
	// Recording the initial WAL generation lets later checks detect replacement or removal.
	s.recordLog(path)
	// Protecting the WAL file prevents SQLite from closing an unrelated file descriptor in this process.
	guard, err := sqlitex.Hold(fsx.Resolved(path), nil)
	if err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Session database WAL guard missing expected locks")
	}
	s.guard = guard
	// Trigger background maintenance for any detached search indexes or pending backfills on the opened file.
	s.spawn(s.mend)
	return db, nil
}

// readers opens the read connection pool for path (up to readPool connections, closed after readIdle idle).
// WAL databases open read-only, while rollback journals open read-write with query_only so crashed journals can roll back.
// Reader opens pause when headroom detects low file-descriptor availability. Caller must own mu.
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

// headroom caps open reader connections based on available file descriptors and recent open failures.
// When descriptors are scarce or an open failed recently, reads reuse existing readers instead of opening more.
type headroom struct {
	path string
	// pool is the reader connection pool once initialized.
	pool atomic.Pointer[sql.DB]
	// open counts currently open reader connections.
	open atomic.Int64
	// held is true while the pool is capped to current open connections.
	held atomic.Bool

	mu sync.Mutex
	// refused counts rejected reader opens since the last warning log.
	refused int64
	logged  time.Time
	// failed records the last reader open failure timestamp.
	failed time.Time
}

// readOpenRetry is the cooldown before opening a new reader after a failure.
const readOpenRetry = 60 * time.Second

// backingOff reports whether a reader open failed within readOpenRetry of now.
func (h *headroom) backingOff(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.failed.IsZero() && now.Sub(h.failed) < readOpenRetry
}

// openFailed records a reader open failure at now.
func (h *headroom) openFailed(now time.Time, err error) {
	h.mu.Lock()
	h.failed = now
	h.mu.Unlock()
	log.Debug().Str("path", h.path).Err(err).Msg("Reader connection open failed, reusing open readers for one minute")
}

// hold caps the pool at its current open readers until fit restores it.
func (h *headroom) hold() {
	if db := h.pool.Load(); db != nil {
		db.SetMaxOpenConns(int(max(h.open.Load(), 1)))
		h.held.Store(true)
	}
}

// fit caps the pool when room is false and restores readPool when room is true, reporting whether a new reader may open.
func (h *headroom) fit(room bool) bool {
	db := h.pool.Load()
	if db == nil {
		return true
	}
	if room {
		if h.held.CompareAndSwap(true, false) {
			db.SetMaxOpenConns(readPool)
			db.SetMaxIdleConns(readPool)
			log.Info().Str("path", h.path).Msg("Session database reader pool growth resumed")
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
		log.Warn().Str("path", h.path).Int64("readers", open).Int64("refused", refused).Msg("Process is near its open file limit, " +
			"pausing new session database reader connections and waiting on existing readers")
	}
	return false
}

// closed decrements open reader count and lowers the pool cap if the pool is at capacity.
// while the process is short of descriptors
func (h *headroom) closed() {
	open := h.open.Add(-1)
	if db := h.pool.Load(); db != nil && h.held.Load() {
		db.SetMaxOpenConns(int(max(open, 1)))
	}
}

// spare wraps a reader connector and enforces descriptor headroom and backoff limits.
type spare struct {
	driver.Connector
	room *headroom
}

// Connect opens a reader connection if headroom and backoff allow, otherwise returning driver.ErrBadConn to reuse an existing reader.
func (c spare) Connect(ctx context.Context) (driver.Conn, error) {
	// Avoid opening new readers during the readOpenRetry window after a failure.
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
		// Reusing existing readers when available, surfacing the error only when no readers are open.
		if c.room.open.Load() > 0 {
			c.room.hold()
			return nil, driver.ErrBadConn
		}
		return nil, err
	}
	conn, ok := opened.(readerConn)
	if !ok {
		opened.Close()
		return nil, fmt.Errorf("SQLite driver opened a reader for %s missing required methods. Reinstall icebath.", c.room.path)
	}
	c.room.open.Add(1)
	return &spareConn{readerConn: conn, room: c.room}, nil
}

// spareConn wraps a reader connection and reports its closure to headroom.
type spareConn struct {
	readerConn
	room *headroom
}

func (c *spareConn) Close() error {
	err := c.readerConn.Close()
	c.room.closed()
	return err
}

// ResetSession checks whether descriptor headroom allows expanding the pool before the next read.
func (c *spareConn) ResetSession(ctx context.Context) error {
	if c.room.held.Load() && !c.room.backingOff(time.Now()) {
		c.room.fit(fdRoom())
	}
	return c.readerConn.ResetSession(ctx)
}

// applicationOf returns the database application ID from its disk header or live connection, or 0 if unset.
func applicationOf(ctx context.Context, db *sql.DB, path string) uint32 {
	if id, ok := probes.ApplicationID(path); ok && id != 0 {
		return id
	}
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return 0
	}
	// SQLite stores application_id as a signed 32-bit integer matching the raw header bits.
	return uint32(int32(id))
}

// writtenText returns the raw config value for key with ${NAME} placeholders unexpanded and whitespace trimmed.
func (s *store) writtenText(key string) string {
	return strings.TrimSpace(cast.ToString(s.config.Written(key)))
}

// file returns the configured database path with leading ~ expanded, rejecting empty or relative paths.
func (s *store) file() (string, error) {
	path := fsx.ExpandHome(strings.TrimSpace(s.config.GetString(sqliteconfig.Path)))
	switch {
	case path == "":
		return "", errors.New("No database file is configured. Set Database file in /settings under Session storage -> SQLite.")
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("Database file in /settings under Session storage -> SQLite is %s, which is not an absolute path. "+
			"Start it with / or ~.", s.writtenText(sqliteconfig.Path))
	}
	return filepath.Clean(path), nil
}

// liveConfig returns the OS config directory for the current user account, ignoring process environment overrides.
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

// startHome captures the ICEBATH_HOME path recorded at process startup, with ~ expanded, or empty if unset, relative, or outside a test
// binary. It is read during package initialization so a test that changes ICEBATH_HOME is still checked against the startup folder.
// Outside test binaries isolated returns before reading it, so the environment is not read there.
var startHome = func() string {
	if !testing.Testing() {
		return ""
	}
	dir := fsx.ExpandHome(strings.TrimSpace(os.Getenv(profilehome.Variable)))
	if !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Clean(dir)
}()

// isolated prevents test binaries from opening a database inside the user's live config directory or startup ICEBATH_HOME.
func isolated(path string) error {
	if !testing.Testing() {
		return nil
	}
	// Block paths inside the ICEBATH_HOME active when tests started.
	if startHome != "" && fsx.Within(fsx.Resolved(path), fsx.Resolved(startHome)) {
		return fmt.Errorf("Test requested session database at %s inside startup folder %s (%s). Use a temporary directory instead.",
			path, startHome, profilehome.Variable)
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
	return fmt.Errorf("Test requested session database at %s inside user config directory %s. Use a temporary directory instead.",
		path, config)
}

// inUse reports whether path matches the store's currently configured database file.
func (s *store) inUse(path string) bool {
	file, err := s.file()
	return err == nil && file == filepath.Clean(path)
}

// connect opens and initializes the writer connection after checking for orphaned WAL locks and setting owner-only permissions.
func (s *store) connect(ctx context.Context, path string) (*sql.DB, error) {
	launch.StartupOf(ctx).Lease(schemaLease, "sessions_schema")
	// Release parked descriptors for unlinked files (such as removed WAL sidecars) without disturbing
	// files that another connection to this database might currently be opening.
	sqlitex.ReleaseRegular("")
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
	// Using a single writer connection serializes writes in-process and preserves locks and file descriptor guards.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := s.init(ctx, db, path); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// replace quarantines an incompatible database file, notifies the user, and opens a fresh database at path.
func (s *store) replace(ctx context.Context, path string, cause error) (*sql.DB, error) {
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
	if err != nil {
		return nil, fmt.Errorf("The session database at %s was created by another version of icebath and could not be moved aside: %s "+
			"Move it manually and restart icebath.", path, strs.Sentence(err.Error()))
	}
	log.Warn().Str("backup", backup).AnErr("reason", cause).
		Msg("Quarantined incompatible session database and started a new one")
	// Clear any damage latch from the replaced file.
	unlatch(path)
	s.registry.Tell(fmt.Sprintf(otherVersionText, backup))
	return s.connect(ctx, path)
}

// lostAside quarantines a database missing its history tables without recreating them, then opens a fresh database.
func (s *store) lostAside(ctx context.Context, path string, lost *historyLost) (*sql.DB, error) {
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	_, release, err := exclusiveRepair(ctx, path)
	if err != nil {
		// Another holder is contention, not a failure of the file: the next use tries again at once instead of waiting out a backoff.
		why := "Another connection has it open, so it could not be moved aside. Stop the other icebath servers and the programs that " +
			"embed one, then try again."
		return nil, lost.kept(path, why, fault.Contention(why, err))
	}
	release()
	backup, err := sqlitex.Aside(path, lostKind)
	if err != nil {
		return nil, lost.kept(path, "It could not be moved aside: "+strs.Sentence(err.Error())+" Move it manually, then restart icebath.", err)
	}
	log.Error().Strs("missing", lost.missing).Str("backup", backup).Msg("Quarantined session database missing history tables and " +
		"started a new one")
	// Clear any damage latch from the replaced file.
	unlatch(path)
	s.registry.Tell(fmt.Sprintf(lostText, backup))
	return s.connect(ctx, path)
}

// whole formats a PRAGMA setting from a nonnegative integer config value, optionally clamped to least.
func (s *store) whole(key, pragma string, least *int) (string, bool, error) {
	text := strings.TrimSpace(s.config.GetString(key))
	if text == "" {
		return "", false, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		_, setting, _ := s.config.Setting(key)
		return "", false, fmt.Errorf("%s must be a non-negative integer, not %q.", setting.Title, s.writtenText(key))
	}
	if least != nil {
		n = max(n, *least)
	}
	return fmt.Sprintf("%s(%d)", pragma, n), true, nil
}

// caching returns per-connection pragmas for page cache size, memory mapping, and temp storage.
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

// dsn returns the writer connection string with pragmas and immediate transaction locking (path is URI-escaped).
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
			log.Warn().Str("synchronous", level).Msg("Ignoring configured synchronous level on macOS and keeping FULL because Darwin fsync() does " +
				"not guarantee write ordering")
		} else {
			pragmas = append(pragmas, "synchronous("+level+")")
		}
	}
	query := url.Values{"_pragma": pragmas, "_txlock": {"immediate"}}
	return sqlitex.URI(path, query.Encode())
}

// init configures journal mode, schema, search indexes, and generation stamp, retrying contended write locks up to writePatience.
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

// prepare validates the schema layout, sets journal mode, and reconciles tables and search indexes in one transaction.
// Already-current schemas skip the write lock. Returns *sqlitex.Mismatch on incompatible layouts or *historyLost when history tables are missing.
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
	// Handle detached index state and acquire the rebuild lock before starting the write transaction.
	b, release, admitted := s.staleAtOpen(ctx, db, path)
	defer release()
	// Skip taking a write lock when the schema and indexes are already current.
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
				Msg("Updated session database schema layout")
		}
		if _, stale, err = meta(ctx, tx, staleKey); err != nil {
			return err
		}
		rebuilt, deferred = false, nil
		switch {
		case stale && admitted:
			// Drop stale index state so searchable recreates the indexes, triggers, and backfills.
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
		log.Warn().Str("path", path).Msg("Recreated detached session search index and triggers at open, running background backfill")
	case deferred != nil && len(b.holders) > 0:
		tellDeferral(*deferred, b.holders)
	}
	s.trigram.Store(cjk)
	s.bigram.Store(cjk)
	s.stale.Store(stale)
	return stamp(ctx, db)
}

// additive migrates the database within tx to the declared table schema, staging changed search indexes as trash,
// reconciling columns and objects, creating missing tables/views/triggers/indexes, and recounting messages if needed.
func additive(ctx context.Context, tx querier, want *sqlitex.Schema, keys []string) (sqlitex.Plan, error) {
	// Stage changed search indexes as trash first so large indexes are not dropped under the write lock.
	if err := trashChanged(ctx, tx, want); err != nil {
		return sqlitex.Plan{}, err
	}
	plan, err := sqlitex.Reconcile(ctx, tx, want)
	if err != nil {
		return plan, err
	}
	// Recount stored messages once missing insert/delete triggers have been recreated.
	var counting int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name IN (?, ?, ?)`, storedInsert, storedDelete,
		storedMove).Scan(&counting); err != nil {
		return plan, err
	}
	for _, ddl := range tableFragments() {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return plan, err
		}
	}
	// Apply key indexes after tables because reconcile only drops differing indexes and never creates missing ones.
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

// settled reports from reads only whether the schema, triggers, views, and indexes are already up to date, and whether indexes are detached.
func settled(ctx context.Context, db *sql.DB, want *sqlitex.Schema, plan sqlitex.Plan, cjk, rebuilding bool) (bool, bool, error) {
	_, stale, err := meta(ctx, db, staleKey)
	if err != nil {
		// Missing tables require a write transaction to create.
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

// driftReason returns missing tables or columns, or why an incompatible schema cannot be migrated in place.
func driftReason(ctx context.Context, q querier) (string, error) {
	reason, _, err := declaredDrift(ctx, q)
	return reason, err
}

// declaredDrift returns driftReason plus whether the schema mismatch cannot be resolved by additive migration.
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

// staleAtOpen checks whether detached search indexes can be rebuilt immediately or must be deferred due to other holders.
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
		log.Warn().Str("path", path).Msg("Deferring detached session search index rebuild while another process owns the rebuild " +
			"lock. Writes continue and searches scan messages")
	}
	return b, release, held
}

// searchable synchronizes search indexes with settings: dropping orphaned shadow tables, disabled indexes,
// rebuilt/dropped indexes, or attached indexes missing triggers, and backfilling existing messages. Detached indexes omit triggers until rebuilt.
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
				log.Warn().Str("index", i.table).Msg("Session search index missed triggers and will be rebuilt from stored messages")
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
		if _, err := tx.ExecContext(ctx, i.body()); err != nil {
			return err
		}
		if stale {
			// Detached indexes omit triggers until rebuilt.
			for _, trigger := range i.triggerNames() {
				if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+trigger); err != nil {
					return err
				}
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, i.triggers()); err != nil {
			return err
		}
	}
	return nil
}

// stamp ensures the database has a persisted generation and matching header application_id so file copies can be detected.
// Stamp failures are non-fatal because later opens retry.
func stamp(ctx context.Context, db *sql.DB) error {
	// Read existing generation first so already-stamped files avoid writes.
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
		// Stamp failures (such as contention with another writer) leave application_id 0; later opens retry.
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
	// Flush application_id from WAL to the main file header via passive checkpoint without blocking.
	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Err(err).Msg("The checkpoint after the session database generation stamp failed")
	}
	return nil
}

// quarantine moves an empty or damaged database file aside so a fresh database can open.
func (s *store) quarantine(ctx context.Context, path string) error {
	kind, size, err := damagedFile(path)
	if err != nil || kind == "" {
		return err
	}
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	backup, err := sqlitex.Aside(path, kind)
	if err != nil {
		return fmt.Errorf("The session database at %s is empty or damaged and could not be moved aside: %s Use Rescue in "+
			"/storage to recover old sessions.", path, strs.Sentence(err.Error()))
	}
	log.Error().Int64("bytes", size).Str("backup", backup).
		Msg("Quarantined empty or damaged session database and started a new one")
	// Clear any damage latch from the replaced file.
	unlatch(path)
	s.registry.Tell(fmt.Sprintf(damagedText, backup))
	return nil
}

// damagedFile inspects path via header probes to detect corruption without closing descriptors that other connections lock.
// Non-regular files or unreadable paths are left for SQLite to handle.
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
		// SQLite initializes a new database when an empty file has no journal.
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

// journalLeft reports whether a non-empty WAL or rollback journal exists beside path.
func journalLeft(path string) bool {
	for _, journal := range []string{"-wal", "-journal"} {
		if info, err := os.Stat(path + journal); err == nil && info.Size() > 0 {
			return true
		}
	}
	return false
}

// secure sets owner-only permissions on the database file and logs without reopening active descriptors, rejecting untrusted symlinks.
func secure(path string, create bool) error {
	if create {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|createFlags, 0o600)
		switch {
		case err == nil:
			f.Close()
		case errors.Is(err, syscall.EISDIR):
			// Defer directory-at-path errors to SQLite.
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
			// Symlinked stores retain the permissions configured on their target.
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
