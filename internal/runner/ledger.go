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

	"github.com/nickheyer/icebath/v2/internal/config"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	outcome TEXT NOT NULL DEFAULT ''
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

// The Attempt status constants record an attempt's progress: claimed and not started, running, or the way it ended. A delivery try is
// claimed while icebath sends it, then completed when the place took it, failed when the place refused it, and unknown when icebath ended
// during the send.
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
	// The Claimed, Started and Finished times record when the attempt was taken, started and ended. Progress is the last time it showed
	// progress
	Claimed, Started, Finished, Progress time.Time
	// Error is why the attempt failed, Halt is why the host stopped it, and Cause is the provider failure kind that ended it. Reason is the
	// failure reason or the turn's own code that ended it, for example rate_limit or truncated
	Error, Halt, Cause, Reason string
	// Exit is the exit code from the program that the run ran. Exited is false when the agent answered the run instead
	Exit   int
	Exited bool
	// Input and Output count the tokens that the model read and wrote for the attempt, and Cost is their price
	Input, Output int64
	Cost          float64
	// Session is the latest session for the run: the requested or new session, then each continuation after a compression. It is empty
	// when the run never had a session
	Session string
	// Address is the destination for a delivery try, and Delivery is the id for the queued result that the try sends. Outcome is how the
	// try ended: delivered, waiting, given up or unknown. For a run, Outcome sums up the delivery results
	Address, Delivery, Outcome string
}

// Query filters a ledger read. An empty field matches every attempt, and the read lists the newest attempts first.
type Query struct {
	// Kind, Run, Source, Origin and Status each match one column exactly
	Kind, Run, Source, Origin, Status string
	// Session matches the attempts with this latest session id
	Session string
	// Before keeps only the attempts claimed before this time, for the page after a page already read. Zero keeps every attempt
	Before time.Time
	// Limit caps the number of attempts read: up to 500, and 100 when zero
	Limit int
	// Offset skips this many matching attempts first, for the next page by count
	Offset int
}

// mostRead caps the attempts that one read returns, and defaultRead is the count when a query has no limit.
const (
	mostRead    = 500
	defaultRead = 100
)

// chainChunk caps the session ids in one IN list, well below the SQLite limit on bound values.
const chainChunk = 500

// ledgers keeps each profile's open ledger. A ledger opens on first use and closes when its profile moves or is deleted, and when icebath
// stops.
type ledgers struct {
	mu   sync.Mutex
	open map[string]*sql.DB
	// closed is set once closeLedgers closed every ledger, and no ledger opens after that
	closed bool
}

// stamp returns the time in the ledger layout, or NULL when the time is zero.
func stamp(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at.UTC().Format(stampLayout)
}

// unstamp returns the time that the ledger kept, or zero when the value is NULL or does not parse.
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

// ledger returns the profile's ledger and opens it on first use. It refuses a profile that does not exist, so a ledger read never creates
// the folder for a deleted profile again.
func (r *Runner) ledger(profile string) (*sql.DB, error) {
	l := &r.ledgers
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, errors.New("icebath is stopping, so the ledger of runs is closed.")
	}
	if db := l.open[profile]; db != nil {
		return db, nil
	}
	if !r.config.Exists(profile) {
		return nil, fmt.Errorf("There is no profile named %s, so it has no ledger of runs.", profile)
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

// openLedger opens the ledger in a profile's runs folder with the journal the profile's settings name, and creates the file with owner-only
// permissions. A damaged ledger, or a ledger with another layout, moves to a backup file and a new ledger starts. That check runs under the
// first-open lock, so only one icebath on this computer runs it at a time.
func openLedger(folder string, journal ledgerJournal) (*sql.DB, error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, fmt.Errorf("The run ledger folder %s can't be created: %s", folder, strs.Full(err.Error()))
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
				log.Error().Str("path", path).Str("backup", backup).Msg("The ledger of runs was damaged, so it was moved aside and a new one starts")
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
			Msg("The ledger of runs has another layout, so it was moved aside and a new one starts")
		db, err = connectLedger(path, journal)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("The ledger of runs %s could not be opened: %s", path, strs.Full(err.Error()))
	}
	return db, nil
}

// connectLedger opens connections to the ledger at the path with the journal named. Every write takes the write lock when it begins and
// waits while another icebath writes, and every commit reaches the disk before it returns. shapeLedger checks the file and brings it to the
// ledger schema in one transaction, so another icebath never sees a half-made ledger.
func connectLedger(path string, journal ledgerJournal) (*sql.DB, error) {
	// The file gets owner-only permissions before SQLite first opens it, regardless of the umask
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		f.Close()
	}
	pragmas := []string{"busy_timeout(10000)", "synchronous(FULL)", "journal_size_limit(8388608)", "foreign_keys(1)"}
	// A checkpoint on macOS waits until the disk holds its pages, since a plain fsync there promises neither that nor their order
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

// shapeLedger readies an open ledger. It refuses a file that another program created, inspects the layout before it changes anything, puts
// the file in the journal named as the file system allows, then sets the schema and the application id in one transaction.
func shapeLedger(ctx context.Context, db *sql.DB, path string, journal ledgerJournal) error {
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if id != 0 && id != ledgerApplication {
		return fmt.Errorf("The file %s is not an icebath ledger. Move it away, then start icebath again.", path)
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

// ledgerJournal is the journal that the profile's settings name for its ledger, and whether the user chose it rather than leaving the
// default
type ledgerJournal struct {
	mode   string
	chosen bool
}

// rollback reports whether the journal named is a rollback journal. Any value but runnerconfig.JournalDelete names a write-ahead log
func (j ledgerJournal) rollback() bool {
	return strings.EqualFold(strings.TrimSpace(j.mode), runnerconfig.JournalDelete)
}

// setJournal puts the open ledger, on a file system of the kind given, in the journal named. A rollback journal replaces a write-ahead log
// only while no other connection has the ledger open, since leaving the log needs the file to itself, so a ledger another icebath has open
// keeps its log until icebath opens it with no other icebath using it. A write-ahead log never starts on a folder shared with a virtual
// machine, nor on a network file system unless the user chose it, and a ledger that has one there keeps it with a warning. A file system
// that refuses a write-ahead log leaves the ledger in the journal it has. The ledger works in either journal, so a journal it can't take
// is logged and the ledger opens anyway.
func setJournal(ctx context.Context, db *sql.DB, path, kind string, journal ledgerJournal) {
	if journal.rollback() {
		if mode, err := rollbackJournal(ctx, db); err != nil || mode != runnerconfig.JournalDelete {
			log.Warn().Str("path", path).Str("mode", mode).Err(err).Msg("The run ledger could not switch to a rollback journal and keeps the " +
				"journal it has. A ledger another icebath has open switches when icebath opens it with no other icebath using it")
		}
		return
	}
	var current string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&current); err != nil {
		log.Debug().Str("path", path).Err(err).Msg("The run ledger's journal could not be read, so the ledger keeps the journal it has")
		return
	}
	vm, network := slices.Contains(fsx.VMKinds, kind), slices.Contains(fsx.NetworkKinds, kind)
	switch {
	case strings.EqualFold(current, runnerconfig.JournalWAL):
		if vm || network {
			log.Warn().Str("path", path).Str("kind", kind).Msg("The run ledger keeps its write-ahead log on a folder shared with a virtual " +
				"machine or over a network, where the log can damage the ledger or hold it up. Pick Rollback journal for Ledger journal in " +
				"/settings under Runs, then start icebath again with no other icebath using the ledger")
		}
	case vm:
		log.Warn().Str("path", path).Str("kind", kind).Msg("The run ledger is in a folder shared with a virtual machine, where a write-ahead " +
			"log damages it without warning, so the ledger keeps a rollback journal")
	case network && !journal.chosen:
		log.Warn().Str("path", path).Str("kind", kind).Msg("The run ledger is on a network file system, where a write-ahead log can hold " +
			"it up, so the ledger keeps a rollback journal. Pick Write-ahead log for Ledger journal in /settings under Runs to use one there")
	default:
		var mode string
		err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode)
		if err != nil || !strings.EqualFold(mode, runnerconfig.JournalWAL) {
			log.Debug().Str("path", path).Str("mode", mode).Msg("The run ledger's file system does not support a write-ahead log")
		}
	}
}

// rollbackJournal switches the ledger to a rollback journal on one connection that waits for no other, and returns the journal the ledger
// is in after the switch. A connection of another icebath then makes the switch fail at once, instead of the switch being tried between
// that icebath's writes. The connection waits for other writers again once the switch is done.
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
		// A connection that would not wait for another icebath's writes leaves the pool, which opens one that waits in its place
		conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	return strings.ToLower(mode), err
}

// write runs the work in one transaction on the profile's ledger. The transaction takes the write lock when it begins.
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
	return tx.Commit()
}

// ledgered writes the work into the profile's ledger and logs a failure. The ledger records the runs, and a run never waits on the ledger.
func (r *Runner) ledgered(profile, what string, work func(tx *sql.Tx) error) {
	if err := r.write(profile, work); err != nil {
		log.Warn().Str("profile", profile).Str("what", what).Err(err).Msg("The ledger of runs could not keep an attempt")
	}
}

// placed writes the current run session into the run's attempt when the run moves to a new session, so RunOf and Runs find the run while
// it is active and after an icebath that stopped cut it off. It does nothing before the attempt is in the ledger.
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
	progress_at, error, halt, cause, reason, exit_code, input_tokens, output_tokens, cost, session, address, delivery, outcome`

// scanAttempt reads the attempt at the current row.
func scanAttempt(rows *sql.Rows) (Attempt, error) {
	var a Attempt
	var scheduled, claimed, started, finished, progress sql.NullString
	var exit sql.NullInt64
	err := rows.Scan(&a.ID, &a.Kind, &a.Run, &a.Source, &a.Origin, &a.Title, &a.Number, &a.Owner, &a.PID, &a.Status, &scheduled, &claimed,
		&started, &finished, &progress, &a.Error, &a.Halt, &a.Cause, &a.Reason, &exit, &a.Input, &a.Output, &a.Cost, &a.Session, &a.Address,
		&a.Delivery, &a.Outcome)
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

// Attempts returns the attempts that match the query in the ledger for the profile in the settings, newest first.
func (r *Runner) Attempts(cfg *config.Config, query Query) ([]Attempt, error) {
	db, err := r.ledger(cfg.Profile())
	if err != nil {
		return nil, err
	}
	var where []string
	var args []any
	for column, value := range map[string]string{"kind": query.Kind, "run": query.Run, "source": query.Source, "origin": query.Origin,
		"status": query.Status, "session": query.Session} {
		if value != "" {
			where = append(where, column+" = ?")
			args = append(args, value)
		}
	}
	// SQLite uses the partial index attempts_session only for a query that repeats the index condition
	if query.Session != "" {
		where = append(where, "session <> ''")
	}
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

// newestIn returns the newest run attempt with a session among the ids. A non-nil before keeps only the attempts claimed at or before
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
	// The window keeps the newest attempt with a session for each run, so a run that icebath took up again counts once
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
		// A run with a deleted session never counts toward the offset, so the offset counts only listed runs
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

// ClaimedProfiles returns the profiles with a schedule claim by this icebath, sorted. Reading the list never takes a claim.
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
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, strs.Random(16), KindRun, source, origin, title, r.services.id, os.Getpid(), AttemptMissed,
			stamp(first), stamp(now), stamp(now), strs.Full(strs.Count(count, "occurrence")+" missed. "+detail))
		return err
	})
}

// prune deletes the ended attempts beyond the age and the count that the profile keeps, oldest first, and the settled deliveries beyond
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
