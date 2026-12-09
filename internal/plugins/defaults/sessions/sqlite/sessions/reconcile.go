package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/launch"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// reconcileStrategy names the declarative repair in Repaired.Strategy, and reconcileScratch ends the name of the working copy that it
	// writes beside the database
	reconcileStrategy = "reconcile_declarative_schema"
	reconcileScratch  = ".reconcile-scratch"
	// firstOpenLock ends the name of the lock file beside a database that sqlitex.FirstOpen takes for every open of the file, the lock under
	// which the shape of the file changes one process at a time, and firstOpenWait is how long an open waits for it
	firstOpenLock = ".quarantine.lock"
	firstOpenWait = 5 * time.Second
	// browseFloor is the shortest busy timeout of a browse connection, so a connection opened as the budget runs out still waits a moment
	browseFloor = 50 * time.Millisecond
	// siblingPoll is how often a browse looks again while another holder has the first-open lock, and siblingGrace is how long past its
	// budget it goes on looking, since another browse finishes its own catch-up within the same budget
	siblingPoll  = 100 * time.Millisecond
	siblingGrace = 500 * time.Millisecond
	// firstOpenNoun and maintenanceNoun name the two locks a browse takes, in a refusal that says one of them can't be used
	firstOpenNoun   = "first-open lock"
	maintenanceNoun = "maintenance lock"
)

// Sentences of the browse catch-up. Each names the database and the drift that the browse found in it
const (
	historyText = "The session database at %s lacks %s (%s). That is a loss and not a layout from an older icebath, so nothing was " +
		"added in its place. See what can be rescued with Rescue in /storage."
	otherText = "The session database at %s has another layout (%s), which adding tables and columns can't mend, so nothing was changed. " +
		"Use Repair in /storage."
	ownedText = "The session database at %s lacks tables or columns that this version of icebath needs (%s), and a running icebath has " +
		"it open (%s), so the browse did not write to it. Quit that icebath and start it again to bring the database up to date."
	unprovenText = "The session database at %s lacks tables or columns that this version of icebath needs (%s), and icebath can't prove " +
		"that no other icebath has it open, because %s. Nothing was changed. Quit the other icebath terminals and servers, then try again."
	slowText = "The session database at %s lacks tables or columns that this version of icebath needs (%s), and it is too large to check " +
		"and update within %s while browsing. Your history is untouched, because nothing was changed. Use Repair in /storage, which has no " +
		"time limit, to bring it up to date, then look again."
	changedText    = "The session database at %s changed while icebath checked it (%s), so nothing was changed. Try again in a moment."
	unwritableText = "The session database at %s lacks tables or columns that this version of icebath needs (%s), but %s is not " +
		"writable for your user, so they can't be added and nothing was changed. Make it writable with chmod u+rw, then try again."
	stuckText = "The session database at %s lacks tables or columns that this version of icebath needs, and they could not be added " +
		"(%s), so nothing was changed. Use Repair in /storage."
	leftText = "The session database at %s still lacks tables or columns that this version of icebath needs after the browse added " +
		"them (%s). Use Repair in /storage."
	siblingText     = "Another icebath is bringing the session database at %s up to date right now (%s). Try again in a moment."
	maintainingText = "Maintenance is running on the session database at %s right now (%s), so the browse changed nothing. Try again in " +
		"a moment."
	lockText = "The session database at %s lacks tables or columns that this version of icebath needs (%s), but its %s can't be " +
		"used (%s), so nothing was changed. Check that your user can write to the folder of the database."
	damagedLagText = "The session database at %s lacks tables or columns that this version of icebath needs, and it is damaged as well " +
		"(%s), so the browse wrote nothing to it. Repair it in /storage, or see what can be rescued with Rescue there."
)

// historyFailure is the failure of a declarative repair of a file that lacks the tables that hold its history, which it names
const historyFailure = "the database lacks %s, and making the history tables again empty would hide the lost sessions. See what can be " +
	"rescued with Rescue in /storage instead"

// errOverBudget is a browse step that ran past its budget. Nothing that the step began is kept
var errOverBudget = errors.New("the browse catch-up of the session database ran past its time budget")

// browseBudget is the one deadline for a step of a browse: the integrity scan, or the catch-up under the first-open lock. A statement
// that runs past it is stopped and rolled back, and a connection waits for a lock no longer than what remains of it
type browseBudget struct{ deadline time.Time }

// newBrowseBudget starts a budget of the given length
func newBrowseBudget(length time.Duration) browseBudget {
	return browseBudget{deadline: time.Now().Add(length)}
}

// remaining returns what is left of the budget, zero once it is spent
func (b browseBudget) remaining() time.Duration {
	return max(time.Until(b.deadline), 0)
}

// busy returns the busy timeout of a connection opened under the budget: what remains of it, and browseFloor at least. A wait for a lock
// runs no statement that the deadline could stop, so the timeout bounds it instead
func (b browseBudget) busy() time.Duration {
	return max(b.remaining(), browseFloor)
}

// check returns errOverBudget once the budget is spent
func (b browseBudget) check() error {
	if b.remaining() <= 0 {
		return errOverBudget
	}
	return nil
}

// bound returns ctx with the deadline of the budget, which stops a statement that runs past it
func (b browseBudget) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithDeadline(ctx, b.deadline)
}

// stopped returns errOverBudget for a failure once the budget is spent, and err itself for a drift the step found, for the end of the
// caller's own context and while the budget lasts
func (b browseBudget) stopped(ctx context.Context, err error) error {
	if _, drift := errors.AsType[*fault.Drift](err); drift || errors.Is(err, errOverBudget) || ctx.Err() != nil {
		return err
	}
	if b.remaining() <= 0 {
		return errOverBudget
	}
	return err
}

// fileStamp is the size and the modification time of one file, when the file is there
type fileStamp struct {
	size, mtime int64
	there       bool
}

// signature stamps a database file and its write-ahead log. A committed write moves one of the two, so a scan vouches for the file only
// while its signature stays the same
type signature [2]fileStamp

// signatureOf returns the signature of the database at path. A write-ahead log that holds no frame counts as no log: a connection that
// can't write, as the scan's is, can leave an empty log behind, and an empty log holds no write
func signatureOf(path string) signature {
	var out signature
	for i, member := range []string{path, path + "-wal"} {
		if info, err := os.Stat(member); err == nil && (member == path || info.Size() > walHeader) {
			out[i] = fileStamp{size: info.Size(), mtime: info.ModTime().UnixNano(), there: true}
		}
	}
	return out
}

// browseScans keeps, for the process, one lock for each database file that a browse holds while it scans and catches the file up, so a
// browse that comes meanwhile waits for that one and then finds its answer, and the signature of each file whose integrity scan ran past
// its budget, so a browse that polls the same file runs no scan again until the file changes. Both are keyed by the database file with
// its links followed
var browseScans = struct {
	sync.Mutex
	locks map[string]*sync.Mutex
	slow  map[string]signature
}{locks: map[string]*sync.Mutex{}, slow: map[string]signature{}}

// scanLock returns the lock that a browse of the database at path holds while it scans and catches the file up
func scanLock(path string) *sync.Mutex {
	key := fsx.Resolved(path)
	browseScans.Lock()
	defer browseScans.Unlock()
	lock, ok := browseScans.locks[key]
	if !ok {
		lock = &sync.Mutex{}
		browseScans.locks[key] = lock
	}
	return lock
}

// SchemaDrift returns why the store file lags the declared layout, each declared table or column that it lacks, read on a connection
// that never makes or changes the file. A file of the declared layout gives an empty string, and a read that fails returns its store
// error
func (a admin) SchemaDrift(ctx context.Context) (string, error) {
	path, err := a.file()
	if err != nil {
		return "", err
	}
	reason, _, err := fileDrift(ctx, path)
	return reason, err
}

// RepairDeclared brings the store file back to the declared layout on a working copy and writes the copy over the file, with a forensic
// copy first when backup is set. The store's own connections are closed while it runs. A refusal that changed nothing is the error, and
// every other failure is in Repaired.Failure
func (a admin) RepairDeclared(ctx context.Context, backup bool) (sessions.Repaired, error) {
	path, err := a.file()
	if err != nil {
		return sessions.Repaired{}, err
	}
	var repaired sessions.Repaired
	err = a.s.exclusively(func() error {
		var err error
		repaired, err = a.s.redeclared(ctx, path, backup, false)
		return err
	})
	// A copy that passed the probe before it went over the file proves the damage latched for the file gone
	if err == nil && repaired.Strategy == reconcileStrategy {
		a.s.mended(path)
	}
	return repaired, err
}

// ReconcileForBrowse adds the tables and columns that the store file lacks within sessions.BrowseReconcileBudget, so a browse can read it,
// and reports whether it added any. A file of the declared layout gives false. Every refusal leaves the file as it was
func (a admin) ReconcileForBrowse(ctx context.Context) (bool, error) {
	path, err := a.file()
	if err != nil {
		return false, err
	}
	return a.s.catchUp(ctx, path)
}

// fileDrift returns the drift of the database at path as declaredDrift words it, read on a connection of its own that can't write and
// never makes the file, with whether the drift is another layout. A read that fails returns its store error
func fileDrift(ctx context.Context, path string) (string, bool, error) {
	var reason string
	var other bool
	err := readFile(path, func(db *sql.DB) error {
		var err error
		reason, other, err = declaredDrift(ctx, db)
		return err
	})
	if err != nil {
		return "", false, translate(path, err)
	}
	return reason, other, nil
}

// fileHistory returns the history tables that the database at path lacks, read on a connection of its own that can't write and never
// makes the file. A read that fails returns its store error
func fileHistory(ctx context.Context, path string) ([]string, error) {
	var missing []string
	err := readFile(path, func(db *sql.DB) error {
		var err error
		missing, err = missingHistory(ctx, db)
		return err
	})
	if err != nil {
		return nil, translate(path, err)
	}
	return missing, nil
}

// missingHistory returns the history tables that the database the querier reaches lacks, in the order of historyTables
func missingHistory(ctx context.Context, q querier) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name IN (`+marks(len(historyTables))+`)`,
		strings2any(historyTables)...)
	if err != nil {
		return nil, err
	}
	found, err := collect(rows)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, table := range historyTables {
		if !slices.Contains(found, table) {
			missing = append(missing, table)
		}
	}
	return missing, nil
}

// declaredShape brings the file the transaction writes to into the declared layout the way an open does, without rebuilding detached
// search indexes: the tables of additive, then the search indexes the settings enable. The one data it writes is what an open writes too:
// the stored message counts when a trigger that counts them was missing, and the backfill marks of a search index it makes again
func declaredShape(ctx context.Context, tx *sql.Tx, want *sqlitex.Schema, keys []string, cjk bool) error {
	plan, err := additive(ctx, tx, want, keys)
	if err != nil {
		return err
	}
	_, stale, err := meta(ctx, tx, staleKey)
	if err != nil {
		return err
	}
	return searchable(ctx, tx, plan, cjk, stale)
}

// driftWords returns what a failed catch-up met in words: the reasons of another layout, or what SQLite or the check said
func driftWords(err error) string {
	if mismatch, other := errors.AsType[*sqlitex.Mismatch](err); other {
		return strings.Join(mismatch.Reasons, ", and ")
	}
	return cited(err)
}

// lagging tells, from reads alone, how the database at path differs from the declared layout in what the declarative repair mends: a
// table or column it lacks, an index, trigger, view or search index table that differs or is missing. It returns an empty string for a
// file that an open would leave as it is, and a *sqlitex.Mismatch for a file of another layout
func (s *store) lagging(ctx context.Context, path string) (string, error) {
	want, err := declare(ctx, s.indexedKeys()...)
	if err != nil {
		return "", err
	}
	cjk := s.config.GetBool(sqliteconfig.CJKFTS)
	var why string
	err = readFile(path, func(db *sql.DB) error {
		plan, err := sqlitex.Inspect(ctx, db, want)
		if err != nil {
			return err
		}
		quiet, _, err := settled(ctx, db, want, plan, cjk, false)
		if err != nil || quiet {
			return err
		}
		if why = changes(plan); why == "" {
			why = "an index, a trigger, a view or a search index table of the declared layout is missing"
		}
		return nil
	})
	return why, err
}

// redeclare runs the declarative repair of the repair task on the database at path, which opens cleanly and lags the declared layout,
// and tells progress what it did. The repair works on the file the store uses only while the store has it closed and this process has
// no read or write in flight
func (s *store) redeclare(ctx context.Context, path string, backup, force bool, progress sessions.Progress) error {
	if backup {
		progress("Repairing it, after making a backup...", sessions.ToneSaid)
	} else {
		progress("Repairing it...", sessions.ToneSaid)
	}
	var repaired sessions.Repaired
	operate := func() error {
		var err error
		repaired, err = s.redeclared(ctx, path, backup, force)
		return err
	}
	var err error
	if s.usesFile(path) {
		err = s.exclusively(operate)
	} else {
		err = operate()
	}
	if repaired.Backup != "" {
		progress("  Backed up the database to "+repaired.Backup+".", sessions.ToneSaid)
	}
	if err != nil {
		return err
	}
	if !repaired.Repaired {
		lines := []string{"The repair failed: " + strs.Sentence(repaired.Failure), "  The database was not changed."}
		if repaired.Backup != "" {
			lines = append(lines, "  The backup is kept at "+repaired.Backup+".")
		}
		return errors.New(strings.Join(lines, "\n"))
	}
	progress("  "+how(repaired.Strategy), sessions.ToneSaid)
	if repaired.Strategy == reconcileStrategy {
		s.mended(path)
	}
	progress(s.recovered(ctx, path), sessions.ToneGood)
	return nil
}

// redeclared repairs the layout of the database at path, which lags the declared layout and is otherwise sound, never on the only copy
// of it. It holds the first-open lock, so no icebath opens the file meanwhile, and then path.repair.lock, which every repair of the file
// takes, and each is a refusal when another holder keeps it. The locked part is redeclaredLocked. The error is a refusal that changed
// nothing in the file, and every other failure is in Repaired.Failure. The caller closes the store's own connections to the file first
func (s *store) redeclared(ctx context.Context, path string, backup, force bool) (sessions.Repaired, error) {
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	var out sessions.Repaired
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		out.Failure = "there is no session database at " + path + " to repair"
		return out, nil
	} else if err != nil {
		out.Failure = fmt.Sprintf("the session database at %s can't be read: %s", path, cited(err))
		return out, nil
	}
	// The repair reads and writes the file through its own connections, which need the store's functions
	if err := registerFunctions(); err != nil {
		return out, err
	}
	var refused error
	err := sqlitex.FirstOpen(path, firstOpenWait, func(locked bool) error {
		if !locked {
			refused = fault.Contention(fmt.Sprintf("Another icebath is opening the session database at %s right now, so the repair stopped "+
				"rather than change its layout under that open. Try again in a moment.", path), nil)
			return nil
		}
		release, held, holder, err := fsx.LockRecorded(ctx, path+".repair.lock", repairWait)
		switch {
		case !held && err != nil:
			refused = fault.Contention(fmt.Sprintf("The repair lock for %s could not be taken (%s), so the repair stopped rather than race "+
				"another icebath that may be repairing the file. Try again in a moment.", path, cited(err)), err)
			return nil
		case !held:
			refused = fault.Contention(fmt.Sprintf("Another icebath is repairing %s right now (%s), so this repair stopped rather than race "+
				"it. Run it again once the other finishes.", path, holder.String()), nil)
			return nil
		}
		defer release()
		out, refused = s.redeclaredLocked(ctx, path, backup, force)
		return nil
	})
	if err != nil {
		return out, err
	}
	return out, refused
}

// redeclaredLocked is the part of redeclared that runs under its locks. A process the holder scan finds, what the scan could not inspect
// unless force goes past it, and a connection SQLite finds holding the file refuse the repair before anything is read. A file that lacks
// the tables that hold its history, a file of another layout and a file that does not open cleanly are left alone, and a file the open
// would leave as it is answers already_healthy. Otherwise the repair makes a forensic copy first when backup is set, takes the file alone,
// copies it whole through SQLite, brings the copy into the declared layout in one transaction, checks it as an open and as a probe would,
// and writes it over the file through SQLite, page by page in one transaction, on the connection that kept every other connection out
// from the copy to the end. The file keeps its identity, so a process that held it reads the new pages and none is left writing a file
// the path no longer names. The journal mode is set again on that connection
func (s *store) redeclaredLocked(ctx context.Context, path string, backup, force bool) (sessions.Repaired, error) {
	var out sessions.Repaired
	if refused := writerRefusal(ctx, path, force); refused != nil {
		return out, refused
	}
	missing, err := fileHistory(ctx, path)
	if err != nil {
		out.Failure = "the database could not be read before the repair: " + cited(err)
		return out, nil
	}
	if len(missing) > 0 {
		out.Failure = fmt.Sprintf(historyFailure, historyNamed(missing))
		return out, nil
	}
	why, err := s.lagging(ctx, path)
	if mismatch, other := errors.AsType[*sqlitex.Mismatch](err); other {
		out.Failure = "the database has another layout, because " + strings.Join(mismatch.Reasons, ", and ") + ", which adding tables and " +
			"columns can't mend"
		return out, nil
	}
	if err != nil {
		out.Failure = "the layout of the database could not be read before the repair: " + cited(err)
		return out, nil
	}
	if why == "" {
		out.Repaired, out.Strategy = true, "already_healthy"
		return out, nil
	}
	// Adding tables and columns is no repair of damage, which the repair of a damaged file mends on a copy of its own
	switch verdict := opensCleanly(ctx, path); {
	case verdict.Unavailable:
		out.Failure = "the database could not be checked before the repair: " + verdict.Reason
		return out, nil
	case !verdict.Healthy():
		out.Failure = "the database does not open cleanly, which adding tables and columns does not mend: " + verdict.Reason
		return out, nil
	}
	// The repaired file comes back in the journal mode of its copy, so the mode is read first to tell a change afterwards
	before := modeBefore(ctx, path)
	if backup {
		// The forensic copy comes before the file is taken alone, since its raw read would drop the locks of that connection
		kept, why := s.forensicBackup(path)
		out.Backup = kept
		if kept == "" {
			out.Failure = "the backup was refused, so the repair stopped rather than change the only copy of the database: " + why
			return out, nil
		}
	}
	guard, release, err := exclusiveRepair(ctx, path)
	if err != nil {
		if contended, ok := errors.AsType[*sqlitex.Contended](err); ok {
			return out, fault.Contention(contended.Error(), contended)
		}
		out.Failure = "the database could not be taken alone for the repair: " + cited(err)
		return out, nil
	}
	defer release()
	scratch := path + reconcileScratch
	if why := scratchRoom(path); why != "" {
		out.Failure = why
		return out, nil
	}
	if failed := unlinkTriple(scratch); failed != "" {
		out.Failure = "a working copy an earlier repair left could not be removed: " + failed
		return out, nil
	}
	// A half reconciled copy beside the database could be taken for the real one
	defer func() {
		if failed := unlinkTriple(scratch); failed != "" {
			log.Warn().Str("path", scratch).Str("left", failed).Msg("The working copy of the session database layout repair could not be removed")
		}
	}()
	deadline, err := snapshotDeadline(path)
	if err != nil {
		out.Failure = fmt.Sprintf("the size of %s could not be read: %s", path, cited(err))
		return out, nil
	}
	if err := timed(ctx, deadline, func(ctx context.Context) error { return guard.Snapshot(ctx, scratch, deadline) }); err != nil {
		out.Failure = fmt.Sprintf("a whole copy of %s to repair could not be made: %s", path, cited(err))
		return out, nil
	}
	if failure := s.reshape(ctx, scratch); failure != "" {
		out.Failure = failure
		log.Error().Str("path", path).Str("reason", failure).Msg("The layout repair of the session database stopped, and the database is " +
			"unchanged")
		return out, nil
	}
	// The promotion copies the reconciled copy, so the time it may take follows the size of that copy
	promoteBy, err := snapshotDeadline(scratch)
	if err != nil {
		out.Failure = fmt.Sprintf("the size of %s could not be read: %s", scratch, cited(err))
		return out, nil
	}
	if err := timed(ctx, promoteBy, func(ctx context.Context) error { return guard.Promote(ctx, scratch, promoteBy) }); err != nil {
		out.Failure = "the repaired copy could not be written over the database, which is unchanged: " + cited(err)
		log.Error().Err(err).Str("path", path).Msg("The reconciled copy of the session database could not be written over it")
		return out, nil
	}
	out.Repaired, out.Strategy, out.JournalBefore = true, reconcileStrategy, before
	log.Warn().Str("path", path).Str("drift", why).Msg("Brought the session database into the declared layout on a copy and wrote the copy " +
		"over it in one transaction")
	s.restoreMode(ctx, guard.Conn(), path, before)
	return out, nil
}

// reshape brings the working copy at scratch into the declared layout in one transaction, then checks it as an open would find it and as
// a probe opens it. It returns why the copy is not fit to go over the database, and an empty string when it is. A copy that lacks a table
// that holds the history is left as it is, since a table can go between the check of the file and the copy
func (s *store) reshape(ctx context.Context, scratch string) string {
	keys := s.indexedKeys()
	want, err := declare(ctx, keys...)
	if err != nil {
		return "the declared layout could not be read: " + cited(err)
	}
	conn, done, err := repairConn(ctx, scratch, "mode=rw&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return "the working copy could not be opened, so the database is unchanged: " + cited(err)
	}
	err = func() error {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		missing, err := missingHistory(ctx, tx)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return &historyLost{missing: missing}
		}
		if err := declaredShape(ctx, tx, want, keys, s.config.GetBool(sqliteconfig.CJKFTS)); err != nil {
			return err
		}
		return tx.Commit()
	}()
	done()
	if lost, gone := errors.AsType[*historyLost](err); gone {
		return fmt.Sprintf(historyFailure, historyNamed(lost.missing))
	}
	if err != nil {
		return "the tables and columns could not be added to the working copy, so the database is unchanged: " + driftWords(err)
	}
	why, err := s.lagging(ctx, scratch)
	switch {
	case err != nil:
		return "the working copy could not be checked after the repair, so the database is unchanged: " + driftWords(err)
	case why != "":
		return "the working copy still differs from the declared layout after the repair, so the database is unchanged: " + why
	}
	if verdict := opensCleanly(ctx, scratch); !verdict.Healthy() {
		return "the repaired copy does not open cleanly, so the database is unchanged: " + verdict.Reason
	}
	return ""
}

// catchUp adds, for a browse, the tables and columns that the database at path lacks, once and within budgets, and reports whether it
// added any. A file of the declared layout answers false at once. It refuses, with a *fault.Drift and nothing written, a file that lacks
// the tables that hold its history, a file of another layout, a file that a running icebath has open, which Owned marks, and a file the
// holder scan can't vouch for. The full integrity scan runs before either lock is taken, within its own budget, so an icebath that opens
// the file meanwhile never waits for the scan: a scan that runs past it refuses, and the signature of the file is kept so the same file is
// not scanned again until it changes, and damage the scan finds is latched and refused as damage. Then the browse takes the maintenance
// lock, so no automatic maintenance runs on the file during the catch-up, and the first-open lock, which an open of the file waits for.
// Under both the drift is read again, the owner looked for again, the signature compared with the one the scan vouched for, the file and
// its folder checked for write access, and the catch-up runs in one transaction within a fresh budget
func (s *store) catchUp(ctx context.Context, path string) (bool, error) {
	reason, other, err := fileDrift(ctx, path)
	if err != nil || reason == "" {
		return false, err
	}
	missing, err := fileHistory(ctx, path)
	if err != nil {
		return false, err
	}
	if len(missing) > 0 {
		return false, &fault.Drift{Text: fmt.Sprintf(historyText, path, historyNamed(missing), reason)}
	}
	if other {
		return false, &fault.Drift{Text: fmt.Sprintf(otherText, path, reason)}
	}
	// A running icebath that has the file open brings it up to date when it opens it again, so the browse never scans or writes beside it
	if refused := ownerRefusal(path, reason); refused != nil {
		return false, refused
	}
	// The first-open lock is tried once for no work, so a lock file that can't be used refuses before any scan
	release, held, err := takeFirstOpen(path)
	if err != nil {
		return false, &fault.Drift{Text: fmt.Sprintf(lockText, path, reason, firstOpenNoun, cited(err)), Err: err}
	}
	if held {
		release()
	}
	scan := scanLock(path)
	scan.Lock()
	defer scan.Unlock()
	if reason, _, err = fileDrift(ctx, path); err != nil || reason == "" {
		return false, err
	}
	tooSlow := func() error {
		// An icebath that opened the file while the browse checked it is the one to bring it up to date
		if holder, _ := browseOwner(path); holder != "" {
			return ownedDrift(path, reason, holder)
		}
		return &fault.Drift{Text: fmt.Sprintf(slowText, path, reason, strs.Span(sessions.BrowseReconcileBudget))}
	}
	vouched, err := verifyClean(ctx, path, tooSlow)
	if err != nil {
		return false, err
	}
	letMaintenance, err := maintenanceHeld(ctx, path, reason)
	if err != nil {
		return false, err
	}
	defer letMaintenance()
	caught := false
	err = underFirstOpen(ctx, path, reason, func(current bool) error {
		if current {
			return nil
		}
		b := newBrowseBudget(sessions.BrowseReconcileBudget)
		if refused := ownerRefusal(path, reason); refused != nil {
			return refused
		}
		// A write since the scan, such as one of an icebath that came and went, leaves bytes the scan never saw
		if signatureOf(path) != vouched {
			return &fault.Drift{Text: fmt.Sprintf(changedText, path, reason)}
		}
		// SQLite makes its journal beside the file, so the folder must be writable as well as the file
		for _, target := range []string{path, filepath.Dir(path)} {
			if err := access(target); err != nil {
				return &fault.Drift{Text: fmt.Sprintf(unwritableText, path, reason, target), Err: err}
			}
		}
		err := s.applyAdditive(ctx, path, b)
		switch {
		case err == nil:
			caught = true
			return nil
		case errors.Is(err, errOverBudget):
			return err
		case readOnlyRefused(err):
			return &fault.Drift{Text: fmt.Sprintf(unwritableText, path, reason, path), Err: err}
		}
		if _, drift := errors.AsType[*fault.Drift](err); drift {
			return &fault.Drift{Text: fmt.Sprintf(stuckText, path, driftWords(err)), Err: err}
		}
		if _, other := errors.AsType[*sqlitex.Mismatch](err); other {
			return &fault.Drift{Text: fmt.Sprintf(stuckText, path, driftWords(err)), Err: err}
		}
		return translate(path, err)
	})
	switch {
	case errors.Is(err, errOverBudget):
		return false, tooSlow()
	case err != nil:
		return false, err
	case !caught:
		return false, nil
	}
	after, _, err := fileDrift(ctx, path)
	if err != nil {
		return false, err
	}
	if after != "" {
		return false, &fault.Drift{Text: fmt.Sprintf(leftText, path, after)}
	}
	log.Warn().Str("path", path).Str("drift", reason).Msg("The session database lagged the declared layout, so a browse added the tables " +
		"and columns it lacked")
	return true, nil
}

// readOnlyRefused reports whether SQLite refused a write because the file or its folder is read-only for this user
func readOnlyRefused(err error) bool {
	if c, ok := code(err); ok && c&0xff == codeReadOnly {
		return true
	}
	return strings.Contains(message(err), "readonly")
}

// browseOwner returns, for a browse, the running icebath other than this process that has the database at path open, as a person reads
// it, or why the holder scan can't prove that none has, when no icebath was found. Both are empty when no icebath has the file open. A
// process that runs another program, such as a reader of the file, owns nothing
func browseOwner(path string) (string, string) {
	var scope *holdScope
	unproven := ""
	for _, h := range foreignHolders(path) {
		if h.unsure || h.pid <= 0 {
			if unproven == "" {
				unproven = h.target
			}
			continue
		}
		if scope == nil {
			found := heldScope(path)
			scope = &found
		}
		if icebathHolder(*scope, h.pid, sqlitex.Argv(h.pid)) {
			return sqlitex.Describe(h.pid), ""
		}
	}
	return "", unproven
}

// icebathHolder reports whether a process that has a store's database open runs icebath: a live process in the process records of the
// store's settings folder, or one whose command line runs an icebath program
func icebathHolder(scope holdScope, pid int, argv []string) bool {
	return scope.live[pid] || len(argv) > 0 && icebathProgram(argv)
}

// ownerRefusal returns the refusal of a browse of the database at path, which lags by reason, while a running icebath has it open or
// while the holder scan can't prove that none has, and nil when no icebath has it open
func ownerRefusal(path, reason string) error {
	holder, unproven := browseOwner(path)
	switch {
	case holder != "":
		return ownedDrift(path, reason, holder)
	case unproven != "":
		return &fault.Drift{Text: fmt.Sprintf(unprovenText, path, reason, strings.TrimSuffix(unproven, "."))}
	}
	return nil
}

// ownedDrift returns the refusal of a browse of the database at path, which lags by reason, while the running icebath holder has it open
func ownedDrift(path, reason, holder string) error {
	return &fault.Drift{Text: fmt.Sprintf(ownedText, path, reason, holder), Owned: true}
}

// lagDamaged returns the refusal of a browse of the lagging database at path that is damaged as well, by detail. It is damage, so every
// caller treats it as a damaged store
func lagDamaged(path, detail string) error {
	return &fault.StoreError{Kind: fault.ErrCorrupt, Text: fmt.Sprintf(damagedLagText, path, detail)}
}

// verifyClean runs the part of a browse before the first-open lock: a file the process latched as damaged is refused as damaged, a file
// whose scan ran past its budget at the same signature is refused by tooSlow without a scan, and otherwise the full integrity scan runs
// within its own budget. A scan that runs past it keeps the signature and refuses by tooSlow, and damage it finds is latched and refused
// as damage, since a column that a read lacks can hide damage elsewhere in the file. It returns the signature that the scan vouches for
func verifyClean(ctx context.Context, path string, tooSlow func() error) (signature, error) {
	if reason, ok := latched(path); ok {
		return signature{}, lagDamaged(path, reason)
	}
	key := fsx.Resolved(path)
	mark := signatureOf(path)
	browseScans.Lock()
	slow, known := browseScans.slow[key]
	browseScans.Unlock()
	if known && slow == mark {
		return signature{}, tooSlow()
	}
	problem, err := integrityProblem(ctx, path, newBrowseBudget(sessions.BrowseReconcileBudget))
	if errors.Is(err, errOverBudget) {
		browseScans.Lock()
		browseScans.slow[key] = mark
		browseScans.Unlock()
		return signature{}, tooSlow()
	}
	if err != nil {
		return signature{}, err
	}
	if problem != "" {
		latch(path, problem)
		return signature{}, lagDamaged(path, problem)
	}
	return mark, nil
}

// integrityProblem runs the full integrity check on the database at path, on a connection of its own that can't write, within the
// budget, and returns the first three problems it reports, joined, or an empty string for a sound file. The full check, and not the
// quick one, since the quick check passes an index with the right number of entries under the wrong keys. A check that SQLite stops on
// damage returns what SQLite said as the problem. A check that runs past the budget returns errOverBudget, and any other failure returns
// its store error
func integrityProblem(ctx context.Context, path string, b browseBudget) (string, error) {
	if err := b.check(); err != nil {
		return "", err
	}
	bounded, cancel := b.bound(ctx)
	defer cancel()
	failed := func(err error) (string, error) {
		if stopped := b.stopped(ctx, err); errors.Is(stopped, errOverBudget) {
			return "", stopped
		}
		if classify(err) == fault.CauseCorrupt {
			return cited(err), nil
		}
		return "", translate(path, err)
	}
	conn, done, err := repairConn(bounded, path, fmt.Sprintf("mode=ro&_pragma=busy_timeout(%d)", b.busy().Milliseconds()))
	if err != nil {
		return failed(err)
	}
	defer done()
	rows, err := conn.QueryContext(bounded, "PRAGMA integrity_check(3)")
	if err != nil {
		return failed(err)
	}
	lines, err := collect(rows)
	if err != nil {
		return failed(err)
	}
	if err := b.check(); err != nil {
		return "", err
	}
	var problems []string
	for _, line := range lines {
		if !strings.EqualFold(strings.TrimSpace(line), "ok") {
			problems = append(problems, line)
		}
	}
	return strings.Join(problems[:min(3, len(problems))], "; "), nil
}

// applyAdditive adds the tables and columns that the database at path lacks, with every other object of the declared layout, in one
// write transaction within the budget, on a connection of its own that writes in full on macOS. It writes no data beyond what
// declaredShape writes, rebuilds no detached search index and stamps nothing. Every declared table and column is read inside the
// transaction before it commits, and a drift left then is a *fault.Drift, so a step that SQLite skipped, a step that failed or a budget
// that ran out leaves the file exactly as it was. A budget that runs out returns errOverBudget
func (s *store) applyAdditive(ctx context.Context, path string, b browseBudget) error {
	if err := b.check(); err != nil {
		return err
	}
	keys := s.indexedKeys()
	want, err := declare(ctx, keys...)
	if err != nil {
		return err
	}
	bounded, cancel := b.bound(ctx)
	defer cancel()
	conn, done, err := repairConn(bounded, path, fmt.Sprintf("mode=rw&_pragma=busy_timeout(%d)&_txlock=immediate", b.busy().Milliseconds()))
	if err != nil {
		return b.stopped(ctx, err)
	}
	defer done()
	tx, err := conn.BeginTx(bounded, nil)
	if err != nil {
		return b.stopped(ctx, err)
	}
	err = func() error {
		if err := declaredShape(bounded, tx, want, keys, s.config.GetBool(sqliteconfig.CJKFTS)); err != nil {
			return err
		}
		reason, _, err := declaredDrift(bounded, tx)
		if err != nil {
			return err
		}
		if reason != "" {
			return &fault.Drift{Text: reason}
		}
		if err := b.check(); err != nil {
			return err
		}
		return tx.Commit()
	}()
	if err != nil {
		tx.Rollback()
		return b.stopped(ctx, err)
	}
	return nil
}

// maintenanceHeld takes the maintenance lock of the database at path, which lags by reason: the lock that lets one process at a time
// run the automatic maintenance of the file, so no cleanup or rewrite of the file runs while the browse changes its shape. It waits for
// another holder as long as the browse budget, the time another browse keeps the lock at most, and returns the release. The lock is
// taken the way every other holder takes it, through fsx.Lock, so they all exclude each other. A holder that keeps it past the wait
// refuses as maintenance in progress, and a lock file that can't be used refuses by name, both with nothing changed
func maintenanceHeld(ctx context.Context, path, reason string) (func(), error) {
	release, err := fsx.Lock(ctx, path+housekeepingLock, sessions.BrowseReconcileBudget)
	if err == nil {
		return release, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if timeout, busy := errors.AsType[*fsx.TimeoutError](err); busy {
		holder := "its holder can't be named"
		if timeout.Holder > 0 {
			holder = "held by " + sqlitex.Describe(timeout.Holder)
		}
		return nil, &fault.Drift{Text: fmt.Sprintf(maintainingText, path, holder), Err: err}
	}
	return nil, &fault.Drift{Text: fmt.Sprintf(lockText, path, reason, maintenanceNoun, cited(err)), Err: err}
}

// underFirstOpen runs fn holding the first-open lock of the database at path, which lags by reason, with whether the file is of the
// declared layout by then. Another holder of the lock, such as another browse or an icebath that opens the file, is waited out by looking
// again every siblingPoll, for the browse budget and siblingGrace at most: the drift gone meanwhile runs fn as current without the lock,
// a running icebath found holding the file refuses as its owner, and a holder that keeps the lock past the bound refuses as busy. A lock
// file that can't be used refuses at once
func underFirstOpen(ctx context.Context, path, reason string, fn func(current bool) error) error {
	deadline := time.Now().Add(sessions.BrowseReconcileBudget + siblingGrace)
	for {
		release, held, err := takeFirstOpen(path)
		if err != nil {
			return &fault.Drift{Text: fmt.Sprintf(lockText, path, reason, firstOpenNoun, cited(err)), Err: err}
		}
		if held {
			return func() error {
				defer release()
				// An icebath that opened the file and let it go, or another browse, may have brought it up to date already
				pending, _, err := fileDrift(ctx, path)
				if err != nil {
					return err
				}
				return fn(pending == "")
			}()
		}
		pending, _, err := fileDrift(ctx, path)
		if err != nil {
			return err
		}
		if pending == "" {
			return fn(true)
		}
		if holder, _ := browseOwner(path); holder != "" {
			return ownedDrift(path, pending, holder)
		}
		if !time.Now().Before(deadline) {
			return &fault.Drift{Text: fmt.Sprintf(siblingText, path, pending)}
		}
		timer := time.NewTimer(siblingPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// takeFirstOpen takes the first-open lock of the database at path without waiting: the lock that sqlitex.FirstOpen takes for every open
// of the file, so no icebath opens the file while the lock is held. The lock file records this process and
// sessions.BrowseReconcilePurpose while it is held, after a pad byte that a holder on Windows locks, the way fsx records the holder of a
// lock file. It returns the release, which clears the record and lets the lock go, and false while another holder has the lock. The error
// says why the lock file can't be used at all
func takeFirstOpen(path string) (func(), bool, error) {
	f, held, err := fsx.OpenLocked(path+firstOpenLock, false)
	if err != nil || !held {
		return nil, false, err
	}
	if f.Truncate(0) == nil {
		_, _ = f.WriteAt([]byte(" "+strconv.Itoa(os.Getpid())+" "+sessions.BrowseReconcilePurpose+"\n"), 0)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = f.Truncate(0)
			f.Close()
		})
	}, true, nil
}
