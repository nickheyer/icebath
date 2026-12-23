package runner

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ledgerSchema is the profile ledger: every run attempt and delivery try, and the results that wait for delivery. The index
// attempts_session finds the runs that ran in a session.
const ledgerSchema = `
CREATE TABLE IF NOT EXISTS attempts (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL CHECK (kind IN ('run', 'delivery')),
	run TEXT NOT NULL DEFAULT '',
	source TEXT NOT NULL DEFAULT '',
	origin TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	attempt INTEGER NOT NULL DEFAULT 1,
	owner TEXT NOT NULL DEFAULT '',
	pid INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL CHECK (status IN ('claimed', 'running', 'completed', 'failed', 'cancelled', 'interrupted', 'unknown', 'missed')),
	scheduled TEXT,
	claimed_at TEXT NOT NULL,
	started_at TEXT,
	finished_at TEXT,
	progress_at TEXT,
	error TEXT NOT NULL DEFAULT '',
	halt TEXT NOT NULL DEFAULT '',
	cause TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	exit_code INTEGER,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cost REAL NOT NULL DEFAULT 0,
	session TEXT NOT NULL DEFAULT '',
	address TEXT NOT NULL DEFAULT '',
	delivery TEXT NOT NULL DEFAULT '',
	outcome TEXT NOT NULL DEFAULT '',
	events TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS attempts_run ON attempts (run, attempt);
CREATE INDEX IF NOT EXISTS attempts_origin ON attempts (source, origin, claimed_at DESC);
CREATE INDEX IF NOT EXISTS attempts_claimed ON attempts (claimed_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS attempts_finished ON attempts (finished_at);
CREATE INDEX IF NOT EXISTS attempts_session ON attempts (session) WHERE session <> '';
CREATE TABLE IF NOT EXISTS deliveries (
	id TEXT PRIMARY KEY,
	batch TEXT NOT NULL DEFAULT '',
	run TEXT NOT NULL DEFAULT '',
	source TEXT NOT NULL DEFAULT '',
	origin TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	address TEXT NOT NULL,
	failure INTEGER NOT NULL DEFAULT 0,
	payload TEXT NOT NULL,
	keyed INTEGER NOT NULL DEFAULT 0,
	state TEXT NOT NULL CHECK (state IN ('waiting', 'sending', 'delivered', 'failed', 'unknown')),
	tries INTEGER NOT NULL DEFAULT 0,
	next_at TEXT,
	error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	owner TEXT NOT NULL DEFAULT '',
	pid INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS deliveries_due ON deliveries (state, next_at);
CREATE INDEX IF NOT EXISTS deliveries_run ON deliveries (run, created_at);
CREATE INDEX IF NOT EXISTS deliveries_batch ON deliveries (batch);
`

// ledgerFile is the ledger file in a profile's runs folder.
const ledgerFile = "executions.db"

// ledgerApplication is the SQLite application id that marks an icebath ledger. shapeLedger refuses a file with another nonzero id.
const ledgerApplication = 1768059502

// stampLayout is the text layout for ledger times: UTC to the nanosecond at a fixed width, so text order matches time order.
const stampLayout = "2006-01-02T15:04:05.000000000Z"

// KindRun and KindDelivery are the attempt kinds in the ledger.
const (
	KindRun      = "run"
	KindDelivery = "delivery"
)

// Attempt status values in the ledger. Delivery attempts are claimed while sending, completed on success, failed on refusal, and unknown
// if icebath exited mid-send.
const (
	AttemptClaimed     = "claimed"
	AttemptRunning     = "running"
	AttemptCompleted   = "completed"
	AttemptFailed      = "failed"
	AttemptCancelled   = "cancelled"
	AttemptInterrupted = "interrupted"
	AttemptUnknown     = "unknown"
	AttemptMissed      = "missed"
)

// Attempt is one run attempt or one delivery try in the ledger.
type Attempt struct {
	ID, Kind string
	// Run is the run id. It is empty when a delivery has no run. Source and Origin identify what started the run, and Title is the run
	// title that the user sees
	Run, Source, Origin, Title string
	// Number is the attempt number within its run, or the try number within its delivery, starting at 1
	Number int
	// Owner is the id for the runner that wrote the attempt, and PID is the process id
	Owner string
	PID   int
	// Status is one of the Attempt status constants
	Status string
	// Scheduled is the schedule occurrence that the attempt serves. It is zero when no schedule started the run
	Scheduled time.Time
	// Attempt lifecycle and heartbeat timestamps are stored in Claimed, Started, Finished, and Progress.
	Claimed, Started, Finished, Progress time.Time
	// Error is the failure message, Halt is the host stop reason, and Cause is the provider error kind. Reason is the failure or turn
	// termination reason (for example, rate_limit or truncated).
	Error, Halt, Cause, Reason string
	// Exit is the subprocess exit code. Exited is false if the agent answered without running a subprocess.
	Exit   int
	Exited bool
	// Input and Output count tokens consumed, and Cost is the total USD cost.
	Input, Output int64
	Cost          float64
	// Session is the latest session ID for the run after any continuations, or empty if none.
	Session string
	// Address is the destination for a delivery attempt, and Delivery is the queued item ID. Outcome summarizes delivery status.
	Address, Delivery, Outcome string
	// Events holds external trigger keys associated with this run (Request.Events), or nil.
	Events []string
}

// Query filters ledger attempt reads. Empty fields match all rows, and results are newest first.
type Query struct {
	// Kind, Run, Source, Origin, and Status match the corresponding columns exactly.
	Kind, Run, Source, Origin, Status string
	// Session matches attempts with this latest session ID.
	Session string
	// Event matches attempts triggered by this external key (Request.Events).
	Event string
	// Before restricts results to attempts claimed before this timestamp for pagination.
	Before time.Time
	// Limit caps returned attempts (up to 500, defaulting to 100 when zero).
	Limit int
	// Offset skips the first Offset matching rows.
	Offset int
}

// Query result limits.
const (
	mostRead    = 500
	defaultRead = 100
)

// chainChunk caps session IDs per SQL IN clause below the SQLite parameter limit.
const chainChunk = 500

// ledgers caches open SQLite handles per profile until profile removal or runner shutdown.
type ledgers struct {
	mu   sync.Mutex
	open map[string]*sql.DB
	// closed prevents opening new ledger handles after closeLedgers runs.
	closed bool
}

// stamp formats at for ledger storage, returning nil for zero times.
func stamp(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at.UTC().Format(stampLayout)
}

// unstamp parses a ledger timestamp string, returning zero if NULL or invalid.
func unstamp(kept sql.NullString) time.Time {
	if !kept.Valid {
		return time.Time{}
	}
	at, err := time.Parse(stampLayout, kept.String)
	if err != nil {
		return time.Time{}
	}
	return at
}

// ledger opens or returns the SQLite database for profile, refusing nonexistent profiles so reads never recreate deleted directories.
func (r *Runner) ledger(profile string) (*sql.DB, error) {
	l := &r.ledgers
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, errors.New("icebath is stopping, so the run ledger is closed.")
	}
	if db := l.open[profile]; db != nil {
		return db, nil
	}
	if !r.config.Exists(profile) {
		return nil, fmt.Errorf("Profile %s does not exist.", profile)
	}
	settings := r.Settings(profile)
	journal := ledgerJournal{mode: settings.GetString(runnerconfig.LedgerJournal), chosen: settings.Configured(runnerconfig.LedgerJournal)}
	db, err := openLedger(r.folder(profile), journal)
	if err != nil {
		return nil, err
	}
	if l.open == nil {
		l.open = map[string]*sql.DB{}
	}
	l.open[profile] = db
	return db, nil
}

// existing returns the profile's ledger only when its file exists, so a read never creates the file. It returns false when the profile has
// no ledger file.
func (r *Runner) existing(profile string) (*sql.DB, bool, error) {
	if !fsx.IsFile(filepath.Join(r.folder(profile), ledgerFile)) {
		return nil, false, nil
	}
	db, err := r.ledger(profile)
	if err != nil {
		return nil, false, err
	}
	return db, true, nil
}

// unledger closes the profile's ledger before its folder moves or is deleted. The next use opens the ledger in the new profile folder.
func (r *Runner) unledger(profile string) {
	l := &r.ledgers
	l.mu.Lock()
	db := l.open[profile]
	delete(l.open, profile)
	l.mu.Unlock()
	if db != nil {
		db.Close()
	}
}

// closeLedgers closes every ledger when icebath stops, and no ledger opens after that.
func (r *Runner) closeLedgers() error {
	l := &r.ledgers
	l.mu.Lock()
	l.closed = true
	open := l.open
	l.open = nil
	l.mu.Unlock()
	var errs []error
	for _, db := range open {
		errs = append(errs, db.Close())
	}
	return errors.Join(errs...)
}

// openLedger opens or creates the SQLite ledger in folder under the first-open lock, moving corrupted or incompatible databases to a backup.
func openLedger(folder string, journal ledgerJournal) (*sql.DB, error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, fmt.Errorf("Failed to create run ledger folder %s: %s", folder, strs.Full(err.Error()))
	}
	path := filepath.Join(folder, ledgerFile)
	var db *sql.DB
	err := sqlitex.FirstOpen(path, 5*time.Second, func(locked bool) error {
		if locked {
			kind, _, err := sqlitex.Damaged(path)
			if err != nil {
				return err
			}
			if kind != "" {
				backup, err := sqlitex.Aside(path, kind)
				if err != nil {
					return err
				}
				log.Error().Str("path", path).Str("backup", backup).Msg("Run ledger was corrupted, moved to backup, and replaced with a new database")
			}
		}
		var err error
		db, err = connectLedger(path, journal)
		if _, other := errors.AsType[*sqlitex.Mismatch](err); !other || !locked {
			return err
		}
		backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
		if err != nil {
			return err
		}
		log.Warn().Str("path", path).Str("backup", backup).
			Msg("Run ledger has an incompatible schema, moved to backup, and replaced with a new database")
		db, err = connectLedger(path, journal)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("Failed to open run ledger %s: %s", path, strs.Full(err.Error()))
	}
	return db, nil
}

// connectLedger configures SQLite connection pragmas and initializes the schema via shapeLedger.
func connectLedger(path string, journal ledgerJournal) (*sql.DB, error) {
	// Set owner-only permissions before SQLite creates the file regardless of umask.
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		f.Close()
	}
	pragmas := []string{"busy_timeout(10000)", "synchronous(FULL)", "journal_size_limit(8388608)", "foreign_keys(1)"}
	// Ensure macOS flushes checkpoints to disk rather than relying on plain fsync.
	if runtime.GOOS == "darwin" {
		pragmas = append(pragmas, "checkpoint_fullfsync(1)")
	}
	uri, err := sqlitex.URI(path, url.Values{"_pragma": pragmas, "_txlock": {"immediate"}}.Encode())
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if err := shapeLedger(context.Background(), db, path, journal); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// shapeLedger validates the SQLite application_id, configures journal mode, and reconciles the schema in one transaction.
func shapeLedger(ctx context.Context, db *sql.DB, path string, journal ledgerJournal) error {
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if id != 0 && id != ledgerApplication {
		return fmt.Errorf("File %s is not an icebath ledger. Move or remove it, then restart icebath.", path)
	}
	want, err := sqlitex.Declare(ctx, ledgerSchema)
	if err != nil {
		return err
	}
	if _, err := sqlitex.Inspect(ctx, db, want); err != nil {
		return err
	}
	setJournal(ctx, db, path, fsx.MountKind(filepath.Dir(fsx.Resolved(path))), journal)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := sqlitex.Reconcile(ctx, tx, want); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, ledgerSchema); err != nil {
		return err
	}
	if id == 0 {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", ledgerApplication)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ledgerJournal records the configured journal mode and whether the user explicitly chose it.
type ledgerJournal struct {
	mode   string
	chosen bool
}

// rollback reports whether the configured journal mode is delete (rollback journal). Any other value selects WAL.
func (j ledgerJournal) rollback() bool {
	return strings.EqualFold(strings.TrimSpace(j.mode), runnerconfig.JournalDelete)
}

// setJournal configures the SQLite journal mode according to settings and filesystem safety. WAL is avoided on VM shared folders and
// defaulted to rollback mode on network filesystems unless explicitly requested, because switching out of WAL requires exclusive access.
func setJournal(ctx context.Context, db *sql.DB, path, kind string, journal ledgerJournal) {
	if journal.rollback() {
		if mode, err := rollbackJournal(ctx, db); err != nil || mode != runnerconfig.JournalDelete {
			log.Warn().Str("path", path).Str("mode", mode).Err(err).Msg("Run ledger could not switch to rollback journal mode and will retain " +
				"its current journal mode until opened exclusively")
		}
		return
	}
	var current string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&current); err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Failed to read run ledger journal mode, keeping current mode")
		return
	}
	vm, network := slices.Contains(fsx.VMKinds, kind), slices.Contains(fsx.NetworkKinds, kind)
	switch {
	case strings.EqualFold(current, runnerconfig.JournalWAL):
		if vm || network {
			log.Warn().Str("path", path).Str("kind", kind).Msg("Run ledger is using WAL on a VM shared folder or network drive, which can " +
				"corrupt or stall the database. Select Rollback journal for Ledger journal in /settings under Runs, then restart icebath " +
				"exclusively.")
		}
	case vm:
		log.Warn().Str("path", path).Str("kind", kind).Msg("Run ledger is in a VM shared folder where WAL can cause silent corruption, " +
			"so rollback journal mode is used")
	case network && !journal.chosen:
		log.Warn().Str("path", path).Str("kind", kind).Msg("Run ledger is on a network file system where WAL can stall, so rollback " +
			"journal mode is used. Select Write-ahead log for Ledger journal in /settings under Runs to override.")
	default:
		var mode string
		err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode)
		if err != nil || !strings.EqualFold(mode, runnerconfig.JournalWAL) {
			log.Debug().Str("path", path).Str("mode", mode).Msg("Run ledger file system does not support WAL mode")
		}
	}
}

// rollbackJournal switches the database to DELETE journal mode without waiting on concurrent connections, restoring busy_timeout afterward.
func rollbackJournal(ctx context.Context, db *sql.DB) (string, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	var wait int64
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&wait); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		return "", err
	}
	var mode string
	err = conn.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode)
	if _, kept := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", wait)); kept != nil {
		// Drop the connection from the pool if restoring busy_timeout failed so future callers get a fresh connection.
		conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	return strings.ToLower(mode), err
}

// write executes work inside a transaction on profile's ledger.
func (r *Runner) write(profile string, work func(tx *sql.Tx) error) error {
	db, err := r.ledger(profile)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.moves.tell()
	return nil
}

// ledgered executes work on profile's ledger and logs errors without blocking run execution.
func (r *Runner) ledgered(profile, what string, work func(tx *sql.Tx) error) {
	if err := r.write(profile, work); err != nil {
		log.Warn().Str("profile", profile).Str("what", what).Err(err).Msg("Failed to write run ledger entry")
	}
}

// placed updates the run attempt's session column when the run transitions to a new session.
func (r *Runner) placed(run *Run) {
	session := run.Current()
	if session == "" || run.try == "" {
		return
	}
	r.ledgered(run.Profile, "run session", func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE attempts SET session = ? WHERE id = ? AND session <> ?", session, run.try, session)
		return err
	})
}

// attemptColumns lists the attempt columns in the order that scanAttempt reads them.
const attemptColumns = `id, kind, run, source, origin, title, attempt, owner, pid, status, scheduled, claimed_at, started_at, finished_at,
	progress_at, error, halt, cause, reason, exit_code, input_tokens, output_tokens, cost, session, address, delivery, outcome, events`

// eventsText encodes deduplicated trigger keys as newline-separated ledger text after collapsing
// whitespace within each key.
func eventsText(keys []string) string {
	var kept []string
	for _, key := range keys {
		if key = strings.Join(strings.Fields(key), " "); key != "" && !slices.Contains(kept, key) {
			kept = append(kept, key)
		}
	}
	return strings.Join(kept, "\n")
}

// scanAttempt reads the attempt at the current row.
func scanAttempt(rows *sql.Rows) (Attempt, error) {
	var a Attempt
	var scheduled, claimed, started, finished, progress sql.NullString
	var exit sql.NullInt64
	var events string
	err := rows.Scan(&a.ID, &a.Kind, &a.Run, &a.Source, &a.Origin, &a.Title, &a.Number, &a.Owner, &a.PID, &a.Status, &scheduled, &claimed,
		&started, &finished, &progress, &a.Error, &a.Halt, &a.Cause, &a.Reason, &exit, &a.Input, &a.Output, &a.Cost, &a.Session, &a.Address,
		&a.Delivery, &a.Outcome, &events)
	if events != "" {
		a.Events = strings.Split(events, "\n")
	}
	a.Scheduled, a.Claimed, a.Started, a.Finished, a.Progress = unstamp(scheduled), unstamp(claimed), unstamp(started), unstamp(finished),
		unstamp(progress)
	a.Exit, a.Exited = int(exit.Int64), exit.Valid
	return a, err
}

// readAttempts runs the statement on the ledger and returns the attempts it selects, in the statement order.
func readAttempts(ctx context.Context, db *sql.DB, statement string, args ...any) ([]Attempt, error) {
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attempt
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// filters returns the SQL conditions, joined by AND, and their arguments that select the attempts matching the filters of q (Kind, Run,
// Source, Origin, Status, Session and Event), without its paging.
func (q Query) filters() ([]string, []any) {
	var where []string
	var args []any
	for _, filter := range []struct{ column, value string }{{"kind", q.Kind}, {"run", q.Run}, {"source", q.Source},
		{"origin", q.Origin}, {"status", q.Status}, {"session", q.Session}} {
		if filter.value != "" {
			where = append(where, filter.column+" = ?")
			args = append(args, filter.value)
		}
	}
	// SQLite uses the partial index attempts_session only for a query that repeats the index condition
	if q.Session != "" {
		where = append(where, "session <> ''")
	}
	// The keys are kept one a line, so a key matches as a whole line.
	if key := eventsText([]string{q.Event}); key != "" {
		where = append(where, "events <> '' AND instr(char(10) || events || char(10), char(10) || ? || char(10)) > 0")
		args = append(args, key)
	}
	return where, args
}

// AttemptsTotal counts the attempts that match the filters of query (Kind, Run, Source, Origin, Status, Session and Event) in the ledger
// for the profile in the settings, ignoring its Before, Limit and Offset.
func (r *Runner) AttemptsTotal(cfg *config.Config, query Query) (int, error) {
	db, err := r.ledger(cfg.Profile())
	if err != nil {
		return 0, err
	}
	where, args := query.filters()
	statement := "SELECT COUNT(*) FROM attempts"
	if len(where) > 0 {
		statement += " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := db.QueryRowContext(context.Background(), statement, args...).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

// Attempts returns the attempts that match the query in the ledger for the profile in the settings, newest first.
func (r *Runner) Attempts(cfg *config.Config, query Query) ([]Attempt, error) {
	db, err := r.ledger(cfg.Profile())
	if err != nil {
		return nil, err
	}
	where, args := query.filters()
	if !query.Before.IsZero() {
		where = append(where, "claimed_at < ?")
		args = append(args, stamp(query.Before))
	}
	statement := "SELECT " + attemptColumns + " FROM attempts"
	if len(where) > 0 {
		statement += " WHERE " + strings.Join(where, " AND ")
	}
	limit := query.Limit
	if limit <= 0 {
		limit = defaultRead
	}
	statement += " ORDER BY claimed_at DESC, id DESC LIMIT ? OFFSET ?"
	args = append(args, min(limit, mostRead), max(query.Offset, 0))
	return readAttempts(context.Background(), db, statement, args...)
}

// RunOf returns the run attempt behind the session, from the ledger for the profile in the settings. RunOf looks at every attempt that ran
// in the session's compression chain. It returns the newest attempt claimed by the time the session started, which made the session or ran
// earlier in the same conversation, and otherwise the newest attempt in the chain. Attempt.Source and Attempt.Origin identify the job, and
// Attempt.Run identifies the execution. RunOf still finds the attempts for a deleted session id. It returns false when no run attempt ran
// in the chain.
func (r *Runner) RunOf(ctx context.Context, cfg *config.Config, session string) (Attempt, bool, error) {
	if session == "" {
		return Attempt{}, false, nil
	}
	db, ok, err := r.existing(cfg.Profile())
	if !ok {
		return Attempt{}, false, err
	}
	store, err := r.Store(cfg)
	if err != nil {
		return Attempt{}, false, err
	}
	chain, err := store.Lineage(ctx, session)
	if err != nil {
		return Attempt{}, false, err
	}
	if !slices.Contains(chain, session) {
		chain = append(chain, session)
	}
	found, err := store.Get(ctx, session)
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		return Attempt{}, false, err
	}
	if created := found.GetCreated(); created != nil {
		if made, ok, err := newestIn(ctx, db, chain, stamp(created.AsTime())); ok || err != nil {
			return made, ok, err
		}
	}
	return newestIn(ctx, db, chain, nil)
}

// newestIn returns the newest run attempt with a session among the ids. A non-nil before retains only the attempts claimed at or before
// that ledger time. It returns false when no attempt matches.
func newestIn(ctx context.Context, db *sql.DB, ids []string, before any) (Attempt, bool, error) {
	var newest Attempt
	found := false
	for chunk := range slices.Chunk(ids, chainChunk) {
		where := "kind = ? AND session <> '' AND session IN (?" + strings.Repeat(", ?", len(chunk)-1) + ")"
		args := []any{KindRun}
		for _, id := range chunk {
			args = append(args, id)
		}
		if before != nil {
			where += " AND claimed_at <= ?"
			args = append(args, before)
		}
		top, err := readAttempts(ctx, db, "SELECT "+attemptColumns+" FROM attempts WHERE "+where+" ORDER BY claimed_at DESC, id DESC LIMIT 1",
			args...)
		if err != nil {
			return Attempt{}, false, err
		}
		if len(top) == 1 && (!found || newer(top[0], newest)) {
			newest, found = top[0], true
		}
	}
	return newest, found, nil
}

// newer reports whether attempt a comes before attempt b in the ledger order: claimed later, or claimed at the same time with a greater id.
func newer(a, b Attempt) bool {
	if !a.Claimed.Equal(b.Claimed) {
		return a.Claimed.After(b.Claimed)
	}
	return a.ID > b.ID
}

// RunSession pairs a run with its live session record.
type RunSession struct {
	// Attempt is the run's latest attempt in a session
	Attempt Attempt
	// Session is the live session record for the attempt's session: the newest continuation after every compression, with its preview
	Session *sessionsv1.Session
}

// Runs lists the runs in the ledger for the profile in the settings that match the source and origin, newest first, each with its live
// session. Each run appears once, with its latest attempt in a session. A run without a session, or with a deleted session, is left out.
// An empty source or origin matches every source or origin, so a scheduler lists the runs for one job with its own source and the job id.
// Limit caps the runs listed: up to 500, and 100 when zero. Offset skips that many listed runs first, for the next page.
func (r *Runner) Runs(ctx context.Context, cfg *config.Config, source, origin string, limit, offset int) ([]RunSession, error) {
	db, ok, err := r.existing(cfg.Profile())
	if !ok {
		return nil, err
	}
	store, err := r.Store(cfg)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultRead
	}
	limit, offset = min(limit, mostRead), max(offset, 0)
	where, args := "kind = ? AND run <> '' AND session <> ''", []any{KindRun}
	if source != "" {
		where, args = where+" AND source = ?", append(args, source)
	}
	if origin != "" {
		where, args = where+" AND origin = ?", append(args, origin)
	}
	// Retain only the latest attempt with a session per run ID to deduplicate recovered runs.
	statement := "SELECT " + attemptColumns + " FROM (SELECT *, ROW_NUMBER() OVER (PARTITION BY run ORDER BY attempt DESC, claimed_at DESC, " +
		"id DESC) AS nth FROM attempts WHERE " + where + ") WHERE nth = 1 ORDER BY claimed_at DESC, id DESC LIMIT ? OFFSET ?"
	batch := min(limit+offset, mostRead)
	tips := map[string]string{}
	var out []RunSession
	for read := 0; len(out) < limit; {
		page, err := readAttempts(ctx, db, statement, append(slices.Clone(args), batch, read)...)
		if err != nil {
			return nil, err
		}
		read += len(page)
		ids := make([]string, len(page))
		for i, a := range page {
			ids[i] = a.Session
		}
		present, err := store.Sessions(ctx, ids)
		if err != nil {
			return nil, err
		}
		kept := map[string]bool{}
		for _, s := range present {
			kept[s.GetId()] = true
		}
		// Skip deleted sessions before applying offset so pagination counts only live runs.
		var listed []Attempt
		for _, a := range page {
			switch {
			case !kept[a.Session]:
			case offset > 0:
				offset--
			case len(out)+len(listed) < limit:
				listed = append(listed, a)
			}
		}
		if len(listed) > 0 {
			live := make([]string, len(listed))
			for i, a := range listed {
				tip, ok := tips[a.Session]
				if !ok {
					if tip, err = store.Tip(ctx, a.Session); err != nil {
						return nil, err
					}
					tips[a.Session] = tip
				}
				live[i] = tip
			}
			records, err := store.Sessions(ctx, live)
			if err != nil {
				return nil, err
			}
			byID := make(map[string]*sessionsv1.Session, len(records))
			for _, s := range records {
				byID[s.GetId()] = s
			}
			for _, a := range listed {
				if s := byID[tips[a.Session]]; s != nil {
					out = append(out, RunSession{Attempt: a, Session: s})
				}
			}
		}
		if len(page) < batch {
			break
		}
	}
	return out, nil
}

// Tally counts the attempts in the profile's ledger that were claimed since the time, by kind then status. It returns nil when the profile
// has no ledger file.
func (r *Runner) Tally(profile string, since time.Time) (map[[2]string]int, error) {
	db, ok, err := r.existing(profile)
	if !ok {
		return nil, err
	}
	rows, err := db.Query("SELECT kind, status, COUNT(*) FROM attempts WHERE claimed_at >= ? GROUP BY kind, status", stamp(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]int{}
	for rows.Next() {
		var kind, status string
		var count int
		if err := rows.Scan(&kind, &status, &count); err != nil {
			return nil, err
		}
		out[[2]string{kind, status}] = count
	}
	return out, rows.Err()
}

// ClaimedProfiles returns the sorted list of profiles with active schedule claims on this runner.
func (r *Runner) ClaimedProfiles() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.claims))
}

// Missed records schedule occurrences that passed without a run, for example the occurrences a job misses while no icebath runs. It writes
// one attempt with the count and the first occurrence.
func (r *Runner) Missed(cfg *config.Config, source, origin, title string, count int, first time.Time, detail string) error {
	if count < 1 {
		return nil
	}
	now := time.Now()
	return r.write(cfg.Profile(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO attempts (id, kind, source, origin, title, owner, pid, status, scheduled, claimed_at, finished_at, error)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, strs.Random(16), KindRun, source, origin, title, r.services.own(), os.Getpid(), AttemptMissed,
			stamp(first), stamp(now), stamp(now), strs.Full(strs.Count(count, "occurrence")+" missed. "+detail))
		return err
	})
}

// Opened reports whether a run of origin from source exists or was accounted for since since, and whether one is live. A run is live
// when it is active in this process or has a live record in any process, including a run cut off by an exit and waiting for recovery.
// It was accounted for when a ledger attempt was claimed at or after since (missed occurrences included) or an ended record started at
// or after since. A scheduler hands an occurrence back to its job only when opened is false, so nothing it would do can have happened.
// opened is true when the ledger cannot be read, because a replay must never run work that may already have run.
func (r *Runner) Opened(cfg *config.Config, source, origin string, since time.Time) (opened, live bool) {
	profile := cfg.Profile()
	matches := func(record Record) bool { return record.Source == source && record.Origin == origin }
	r.mu.Lock()
	for _, run := range r.live {
		if run.Profile == profile && run.Source == source && run.Origin == origin {
			r.mu.Unlock()
			return true, true
		}
	}
	r.mu.Unlock()
	records, _ := filepath.Glob(filepath.Join(r.folder(profile), "live", "*"+recordExt))
	for _, path := range records {
		if record, ok := readRecord(path); ok && matches(record) {
			return true, true
		}
	}
	if fsx.IsFile(filepath.Join(r.folder(profile), ledgerFile)) {
		db, err := r.ledger(profile)
		if err != nil {
			return true, false
		}
		var found int
		err = db.QueryRow("SELECT COUNT(*) FROM attempts WHERE kind = ? AND source = ? AND origin = ? AND claimed_at >= ?", KindRun, source, origin,
			stamp(since)).Scan(&found)
		if err != nil || found > 0 {
			return true, false
		}
	}
	for _, file := range r.endedFiles(profile) {
		if record, ok := r.readings.record(file); ok && matches(record) && !record.Started.Before(since) {
			return true, false
		}
	}
	return false, false
}

// prune deletes ended attempts beyond the profile's age and count retention limits, oldest first, and finished deliveries beyond
// the same limits. A delivery that waits, or that icebath sends now, is never deleted.
func (r *Runner) prune(cfg *config.Config) {
	r.ledgered(cfg.Profile(), "prune", func(tx *sql.Tx) error {
		finished := "finished_at IS NOT NULL"
		if age := cfg.GetDuration(runnerconfig.LedgerAge); age > 0 {
			cut := stamp(time.Now().Add(-age))
			if _, err := tx.Exec("DELETE FROM attempts WHERE "+finished+" AND finished_at < ?", cut); err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM deliveries WHERE state IN (?, ?, ?) AND updated_at < ?", DeliveryDelivered, DeliveryFailed,
				DeliveryUnknown, cut); err != nil {
				return err
			}
		}
		kept := max(cfg.GetInt(runnerconfig.LedgerKept), 1)
		if _, err := tx.Exec(`DELETE FROM attempts WHERE id IN (SELECT id FROM attempts WHERE `+finished+`
			ORDER BY finished_at DESC, claimed_at DESC, id DESC LIMIT -1 OFFSET ?)`, kept); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM deliveries WHERE id IN (SELECT id FROM deliveries WHERE state IN (?, ?, ?)
			ORDER BY updated_at DESC, id DESC LIMIT -1 OFFSET ?)`, DeliveryDelivered, DeliveryFailed, DeliveryUnknown, kept)
		return err
	})
}
