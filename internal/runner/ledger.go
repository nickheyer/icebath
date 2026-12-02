package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Shape of the ledger of a profile: every attempt of its runs and every try of its deliveries, and its results waiting to be delivered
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

// File of the ledger in the folder of a profile's runs
const ledgerFile = "executions.db"

// Mark of a ledger of icebath, which a file another program made lacks
const ledgerApplication = 1768059502

// Layout the ledger keeps times in: UTC to the nanosecond at one width, so the order of the text is the order of the times
const stampLayout = "2006-01-02T15:04:05.000000000Z"

// Kinds of attempt the ledger keeps
const (
	KindRun      = "run"
	KindDelivery = "delivery"
)

// How an attempt stands in the ledger: taken and not started, going on, or how it ended. A try of a delivery is claimed while it is sent,
// then completed when it went, failed when it did not, unknown when icebath ended while it was sent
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

// One attempt of a run or one try of a delivery, as the ledger keeps it
type Attempt struct {
	ID, Kind string
	// Run it is of, empty for a delivery of no run; what started that and what of it, and what a person calls it
	Run, Source, Origin, Title string
	// Its number among the attempts of its run, or among the tries of its delivery, from 1
	Number int
	// Runner and process that made it
	Owner string
	PID   int
	// One of the Attempt statuses
	Status string
	// Occurrence of a schedule it is of, zero for none
	Scheduled time.Time
	// When it was taken, started, ended and last showed it moves
	Claimed, Started, Finished, Progress time.Time
	// Why it failed, why the host stopped it, the kind of the provider's failure that ended it
	Error, Halt, Cause string
	// Code the program a run was exited with, Exited false for a run the agent answered
	Exit   int
	Exited bool
	// Tokens the model read and wrote for it, and what that cost
	Input, Output int64
	Cost          float64
	// Session it ran in, empty for one of none
	Session string
	// Place a try of a delivery was sent to, and the result of the queue it is a try of; how it came out: delivered, waiting, given up or
	// unknown, and for a run how its results came out
	Address, Delivery, Outcome string
}

// What a reading of the ledger takes, newest first
type Query struct {
	Kind, Run, Source, Origin, Status string
	// Attempts taken before this time alone, for the page after one already read; any when zero
	Before time.Time
	// Most attempts read, at most 500, 100 when zero
	Limit int
}

// Most attempts one reading takes, and how many when it names no number
const (
	mostRead    = 500
	defaultRead = 100
)

// The ledgers of the profiles, each opened on first use and closed as its profile moves or goes and as icebath stops
type ledgers struct {
	mu   sync.Mutex
	open map[string]*sql.DB
	// Close let go of them, after which none opens
	closed bool
}

// The time as the ledger keeps it, NULL for none
func stamp(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at.UTC().Format(stampLayout)
}

// The time the ledger kept, zero for none or one that does not read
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

// Ledger of the profile, opened on its first use: refused for a profile that is not there, so its folder is never made again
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
	if profile != r.config.Profile() && !r.config.Exists(profile) {
		return nil, fmt.Errorf("There is no profile named %s, so it has no ledger of runs.", profile)
	}
	db, err := openLedger(r.folder(profile))
	if err != nil {
		return nil, err
	}
	if l.open == nil {
		l.open = map[string]*sql.DB{}
	}
	l.open[profile] = db
	return db, nil
}

// Lets go of the ledger of the profile, its folder about to move or go; the next use opens it again where the profile is then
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

// Lets go of every ledger as icebath stops, none opening after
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

// Opens the ledger in the folder of a profile's runs, made owner only: a damaged file, or one of another layout, moved aside under the
// lock of its first open so a new one starts, one icebath of this computer at a time
func openLedger(folder string) (*sql.DB, error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, fmt.Errorf("The folder %s of the ledger of runs can't be made: %s", folder, strs.Full(err.Error()))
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
		db, err = connectLedger(path)
		if _, other := errors.AsType[*sqlitex.Mismatch](err); !other || !locked {
			return err
		}
		backup, err := sqlitex.Aside(path, sqlitex.OtherVersion)
		if err != nil {
			return err
		}
		log.Warn().Str("path", path).Str("backup", backup).Msg("The ledger of runs has another layout, so it was moved aside and a new one starts")
		db, err = connectLedger(path)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("The ledger of runs %s could not be opened: %s", path, strs.Full(err.Error()))
	}
	return db, nil
}

// Connections to the ledger at the path: every write taking the write lock as it begins, waiting for another icebath's, each kept on disk
// before it returns; the file checked and brought into the ledger's shape in one transaction, so another icebath never sees it half made
func connectLedger(path string) (*sql.DB, error) {
	// Made owner only before SQLite first opens it, whatever the umask
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		f.Close()
	}
	pragmas := []string{"busy_timeout(10000)", "synchronous(FULL)", "journal_size_limit(8388608)", "foreign_keys(1)"}
	db, err := sql.Open("sqlite", "file:"+path+"?"+url.Values{"_pragma": pragmas, "_txlock": {"immediate"}}.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if err := shapeLedger(context.Background(), db, path); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Readies an open ledger: one another program made refused, one of another layout found before anything of it changes, its journal a
// write-ahead log where the file system keeps one, then its shape and its mark given in one transaction
func shapeLedger(ctx context.Context, db *sql.DB, path string) error {
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if id != 0 && id != ledgerApplication {
		return fmt.Errorf("The file %s is not a ledger of icebath. Move it aside, then start icebath again.", path)
	}
	want, err := sqlitex.Declare(ctx, ledgerSchema)
	if err != nil {
		return err
	}
	if _, err := sqlitex.Inspect(ctx, db, want); err != nil {
		return err
	}
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
		log.Debug().Str("path", path).Str("mode", mode).Msg("The ledger of runs keeps no write-ahead log on its file system")
	}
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

// Does the work in one transaction of the profile's ledger, which takes the write lock as it begins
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

// Writes the work into the profile's ledger, a failure said in the log: the ledger records what goes on, and what goes on does not wait
// on it
func (r *Runner) ledgered(profile, what string, work func(tx *sql.Tx) error) {
	if err := r.write(profile, work); err != nil {
		log.Warn().Str("profile", profile).Str("what", what).Err(err).Msg("The ledger of runs could not keep an attempt")
	}
}

// Columns of an attempt as a reading takes them, in the order scan reads them
const attemptColumns = `id, kind, run, source, origin, title, attempt, owner, pid, status, scheduled, claimed_at, started_at, finished_at,
	progress_at, error, halt, cause, exit_code, input_tokens, output_tokens, cost, session, address, delivery, outcome`

// The attempt of the row the reading is at
func scanAttempt(rows *sql.Rows) (Attempt, error) {
	var a Attempt
	var scheduled, claimed, started, finished, progress sql.NullString
	var exit sql.NullInt64
	err := rows.Scan(&a.ID, &a.Kind, &a.Run, &a.Source, &a.Origin, &a.Title, &a.Number, &a.Owner, &a.PID, &a.Status, &scheduled, &claimed,
		&started, &finished, &progress, &a.Error, &a.Halt, &a.Cause, &exit, &a.Input, &a.Output, &a.Cost, &a.Session, &a.Address, &a.Delivery,
		&a.Outcome)
	a.Scheduled, a.Claimed, a.Started, a.Finished, a.Progress = unstamp(scheduled), unstamp(claimed), unstamp(started), unstamp(finished),
		unstamp(progress)
	a.Exit, a.Exited = int(exit.Int64), exit.Valid
	return a, err
}

// Attempts of the profile of the settings the query names, newest first
func (r *Runner) Attempts(cfg *config.Config, query Query) ([]Attempt, error) {
	db, err := r.ledger(cfg.Profile())
	if err != nil {
		return nil, err
	}
	var where []string
	var args []any
	for column, value := range map[string]string{"kind": query.Kind, "run": query.Run, "source": query.Source, "origin": query.Origin,
		"status": query.Status} {
		if value != "" {
			where = append(where, column+" = ?")
			args = append(args, value)
		}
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
	statement += " ORDER BY claimed_at DESC, id DESC LIMIT ?"
	args = append(args, min(limit, mostRead))
	rows, err := db.QueryContext(context.Background(), statement, args...)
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

// How many attempts of each kind and status the ledger of the profile keeps that were taken since the time, by kind then status
func (r *Runner) Tally(profile string, since time.Time) (map[[2]string]int, error) {
	if !fsx.IsFile(filepath.Join(r.folder(profile), ledgerFile)) {
		return nil, nil
	}
	db, err := r.ledger(profile)
	if err != nil {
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

// Profiles whose schedules this icebath holds the claim on now, none taken by asking
func (r *Runner) ClaimedProfiles() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.claims))
}

// Books occurrences of a schedule that were let pass without a run, such as those a job misses while no icebath runs, as one attempt that
// names how many and the first of them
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

// Lets the attempts that ended go past the age and the number the profile keeps, the oldest first, and the deliveries that settled with
// them; a delivery waiting or being sent is never let go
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
