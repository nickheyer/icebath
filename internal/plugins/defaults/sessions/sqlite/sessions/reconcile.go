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

	"github.com/lotekrelay/icebath/v2/internal/launch"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// reconcileStrategy identifies declarative schema reconciliation in Repaired.Strategy, and reconcileScratch is its temp copy suffix.
	reconcileStrategy = "reconcile_declarative_schema"
	reconcileScratch  = ".reconcile-scratch"
	// firstOpenLock serializes schema initialization/reconciliation with sqlitex.FirstOpen within firstOpenWait.
	firstOpenLock = ".quarantine.lock"
	firstOpenWait = 5 * time.Second
	// browseFloor sets the minimum SQLite busy timeout while reconciling during a browse call.
	browseFloor = 50 * time.Millisecond
	// siblingPoll and siblingGrace govern waiting for a concurrent browse holding the first-open lock.
	siblingPoll  = 100 * time.Millisecond
	siblingGrace = 500 * time.Millisecond
	// Lock display nouns used in drift errors when lock files cannot be opened.
	firstOpenNoun   = "first-open lock"
	maintenanceNoun = "maintenance lock"
)

// User-facing browse schema drift messages.
const (
	historyText = "The session database at %s is missing %s (%s). That is data loss rather than an older icebath schema, so nothing was " +
		"recreated. Check /storage rescue to recover any remaining data."
	otherText = "The session database at %s has an incompatible schema (%s) that additive reconciliation cannot repair, so nothing was changed. " +
		"Use /storage repair."
	ownedText = "The session database at %s is missing tables or columns required by this version of icebath (%s), and an active icebath process has " +
		"it open (%s), so browse left it untouched. Quit that process and restart to update the database."
	unprovenText = "The session database at %s is missing tables or columns required by this version of icebath (%s), and icebath cannot verify " +
		"that no other icebath process has it open (%s). Nothing was changed. Stop the other icebath servers and the programs that embed " +
		"one, then try again."
	slowText = "The session database at %s is missing tables or columns required by this version of icebath (%s), and it is too large to verify " +
		"and update within %s during browse. Nothing was changed. Run /storage repair (unbounded) to update it, then try again."
	changedText    = "The session database at %s was modified while icebath checked it (%s), so nothing was changed. Try again in a moment."
	unwritableText = "The session database at %s is missing tables or columns required by this version of icebath (%s), and %s is not " +
		"writable, so nothing was changed. Make it writable with chmod u+rw, then try again."
	stuckText = "The session database at %s is missing required tables or columns and they could not be added (%s), so nothing was changed. " +
		"Use /storage repair."
	leftText = "The session database at %s is still missing required tables or columns after browse reconciliation (%s). " +
		"Use /storage repair."
	siblingText     = "Another icebath process is updating the session database at %s (%s). Try again in a moment."
	maintainingText = "Maintenance is running on the session database at %s (%s), so nothing was changed. Try again in a moment."
	lockText        = "The session database at %s is missing tables or columns required by this version of icebath (%s), and its %s cannot be " +
		"used (%s), so nothing was changed. Verify write permissions on the database directory."
	damagedLagText = "The session database at %s is missing required tables or columns and is also corrupt (%s), so browse left it untouched. " +
		"Run /storage repair or /storage rescue to inspect and recover it."
)

// historyFailure explains why declarative repair refuses to recreate missing core history tables.
const historyFailure = "the database is missing %s because recreating empty history tables would hide lost sessions. " +
	"Check /storage rescue instead"

// errOverBudget indicates a browse verification or reconciliation step exceeded its deadline without persisting changes.
var errOverBudget = errors.New("browse session database schema reconciliation exceeded its time budget")

// browseBudget tracks a deadline shared across integrity scans or lock-guarded browse catch-up steps.
type browseBudget struct{ deadline time.Time }

// newBrowseBudget returns a browseBudget expiring after length.
func newBrowseBudget(length time.Duration) browseBudget {
	return browseBudget{deadline: time.Now().Add(length)}
}

// remaining returns the remaining duration until deadline, clamped at zero.
func (b browseBudget) remaining() time.Duration {
	return max(time.Until(b.deadline), 0)
}

// busy returns a busy timeout bounded by the remaining budget with a minimum of browseFloor.
func (b browseBudget) busy() time.Duration {
	return max(b.remaining(), browseFloor)
}

// check returns errOverBudget if the budget has expired.
func (b browseBudget) check() error {
	if b.remaining() <= 0 {
		return errOverBudget
	}
	return nil
}

// bound derives a context limited to the remaining budget deadline.
func (b browseBudget) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithDeadline(ctx, b.deadline)
}

// stopped converts post-deadline errors into errOverBudget while preserving drift errors and caller cancellations.
func (b browseBudget) stopped(ctx context.Context, err error) error {
	if _, drift := errors.AsType[*fault.Drift](err); drift || errors.Is(err, errOverBudget) || ctx.Err() != nil {
		return err
	}
	if b.remaining() <= 0 {
		return errOverBudget
	}
	return err
}

// fileStamp captures a file's size and modification time when present.
type fileStamp struct {
	size, mtime int64
	there       bool
}

// signature timestamps the main database file and WAL file to detect concurrent writes after a scan.
type signature [2]fileStamp

// signatureOf reads the database signature, ignoring empty WAL files with no committed frames.
func signatureOf(path string) signature {
	var out signature
	for i, member := range []string{path, path + "-wal"} {
		if info, err := os.Stat(member); err == nil && (member == path || info.Size() > walHeader) {
			out[i] = fileStamp{size: info.Size(), mtime: info.ModTime().UnixNano(), there: true}
		}
	}
	return out
}

// browseScans tracks per-file scan locks and file signatures after timed-out integrity checks,
// keyed by resolved database path. Each map is made by its first entry.
var browseScans struct {
	sync.Mutex
	locks map[string]*sync.Mutex
	slow  map[string]signature
}

// scanLock returns the per-file mutex used during browse integrity checks and schema reconciliation.
func scanLock(path string) *sync.Mutex {
	key := fsx.Resolved(path)
	browseScans.Lock()
	defer browseScans.Unlock()
	lock, ok := browseScans.locks[key]
	if !ok {
		lock = &sync.Mutex{}
		if browseScans.locks == nil {
			browseScans.locks = map[string]*sync.Mutex{}
		}
		browseScans.locks[key] = lock
	}
	return lock
}

// noteSlow records mark as the signature of the database at key whose integrity check ran over budget. Caller must hold browseScans.
func noteSlow(key string, mark signature) {
	if browseScans.slow == nil {
		browseScans.slow = map[string]signature{}
	}
	browseScans.slow[key] = mark
}

// SchemaDrift describes missing schema tables or columns using a read-only connection without creating the file.
func (a admin) SchemaDrift(ctx context.Context) (string, error) {
	path, err := a.file()
	if err != nil {
		return "", err
	}
	reason, _, err := fileDrift(ctx, path)
	return reason, err
}

// RepairDeclared reconciles schema drift onto a scratch copy and atomically promotes it over the store file,
// creating an optional forensic backup first while store connections are paused.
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
	// Clearing the corruption latch after a clean reconciled promotion.
	if err == nil && repaired.Strategy == reconcileStrategy {
		a.s.mended(path)
	}
	return repaired, err
}

// ReconcileForBrowse applies missing additive tables and columns within BrowseReconcileBudget for read-only browse access.
func (a admin) ReconcileForBrowse(ctx context.Context) (bool, error) {
	path, err := a.file()
	if err != nil {
		return false, err
	}
	return a.s.catchUp(ctx, path)
}

// fileDrift reads schema drift on a read-only connection and reports whether the file has an incompatible schema.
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

// fileHistory returns any missing core history tables using a read-only connection.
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

// missingHistory returns core history tables absent from sqlite_master in historyTables order.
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

// declaredShape applies additive tables/columns and search indexes inside tx without rebuilding detached FTS indexes.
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

// driftWords formats schema mismatch reasons or cited errors for user-facing failure details.
func driftWords(err error) string {
	if mismatch, other := errors.AsType[*sqlitex.Mismatch](err); other {
		return strings.Join(mismatch.Reasons, ", and ")
	}
	return cited(err)
}

// lagging inspects path in read-only mode for missing or divergent schema objects that declarative repair can add.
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
			why = "an index, trigger, view, or search index table in the expected schema is missing"
		}
		return nil
	})
	return why, err
}

// redeclare runs declarative schema repair on a healthy but outdated database, reporting progress.
func (s *store) redeclare(ctx context.Context, path string, backup, force bool, progress sessions.Progress) error {
	if backup {
		progress("Backing up and repairing the database...", sessions.ToneSaid)
	} else {
		progress("Repairing the database...", sessions.ToneSaid)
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
		lines := []string{"Repair failed: " + strs.Sentence(repaired.Failure), "  The database was not changed."}
		if repaired.Backup != "" {
			lines = append(lines, "  Backup saved at "+repaired.Backup+".")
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

// redeclared executes lock-coordinated declarative schema repair after acquiring the first-open and repair locks.
func (s *store) redeclared(ctx context.Context, path string, backup, force bool) (sessions.Repaired, error) {
	launch.StartupOf(ctx).Lease(repairLease, "sessions_repair")
	var out sessions.Repaired
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		out.Failure = "no session database exists at " + path + " to repair"
		return out, nil
	} else if err != nil {
		out.Failure = fmt.Sprintf("cannot read session database at %s: %s", path, cited(err))
		return out, nil
	}
	// Standalone repair connections need custom SQLite functions registered.
	if err := registerFunctions(); err != nil {
		return out, err
	}
	var refused error
	err := sqlitex.FirstOpen(path, firstOpenWait, func(locked bool) error {
		if !locked {
			refused = fault.Contention(fmt.Sprintf("Another icebath process is opening the session database at %s right now, so repair stopped "+
				"before modifying the schema. Try again in a moment.", path), nil)
			return nil
		}
		release, held, holder, err := fsx.LockRecorded(ctx, path+".repair.lock", repairWait)
		switch {
		case !held && err != nil:
			refused = fault.Contention(fmt.Sprintf("Could not acquire repair lock for %s (%s), so repair stopped to avoid racing "+
				"another process. Try again in a moment.", path, cited(err)), err)
			return nil
		case !held:
			refused = fault.Contention(fmt.Sprintf("Another icebath process is repairing %s (%s), stopping repair. "+
				"Try again once it finishes.", path, holder.String()), nil)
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

// redeclaredLocked verifies file health and exclusivity, snapshots path, reconciles the copy, and promotes pages in place.
func (s *store) redeclaredLocked(ctx context.Context, path string, backup, force bool) (sessions.Repaired, error) {
	var out sessions.Repaired
	if refused := writerRefusal(ctx, path, force); refused != nil {
		return out, refused
	}
	missing, err := fileHistory(ctx, path)
	if err != nil {
		out.Failure = "cannot read database before repair: " + cited(err)
		return out, nil
	}
	if len(missing) > 0 {
		out.Failure = fmt.Sprintf(historyFailure, historyNamed(missing))
		return out, nil
	}
	why, err := s.lagging(ctx, path)
	if mismatch, other := errors.AsType[*sqlitex.Mismatch](err); other {
		out.Failure = "the database has an incompatible schema because " + strings.Join(mismatch.Reasons, ", and ") + ", which additive " +
			"changes cannot fix"
		return out, nil
	}
	if err != nil {
		out.Failure = "cannot inspect database schema before repair: " + cited(err)
		return out, nil
	}
	if why == "" {
		out.Repaired, out.Strategy = true, "already_healthy"
		return out, nil
	}
	// Verifying integrity before attempting additive reconciliation, since damaged files use corruption repair instead.
	switch verdict := opensCleanly(ctx, path); {
	case verdict.Unavailable:
		out.Failure = "cannot verify database before repair: " + verdict.Reason
		return out, nil
	case !verdict.Healthy():
		out.Failure = "database failed integrity check (additive repair does not fix corruption): " + verdict.Reason
		return out, nil
	}
	// Record initial journal mode so callers see whether promotion changed it.
	before := modeBefore(ctx, path)
	if backup {
		// Create forensic backup before acquiring the exclusive SQLite lock so raw copy works cleanly.
		kept, why := s.forensicBackup(path)
		out.Backup = kept
		if kept == "" {
			out.Failure = "backup failed, so repair stopped rather than modifying the only copy: " + why
			return out, nil
		}
	}
	guard, release, err := exclusiveRepair(ctx, path)
	if err != nil {
		if contended, ok := errors.AsType[*sqlitex.Contended](err); ok {
			return out, fault.Contention(contended.Error(), contended)
		}
		out.Failure = "cannot acquire exclusive database lock for repair: " + cited(err)
		return out, nil
	}
	defer release()
	scratch := path + reconcileScratch
	if why := scratchRoom(path); why != "" {
		out.Failure = why
		return out, nil
	}
	if failed := unlinkTriple(scratch); failed != "" {
		out.Failure = "cannot remove leftover temporary copy from prior repair: " + failed
		return out, nil
	}
	// Ensure partial scratch files do not linger beside the database.
	defer func() {
		if failed := unlinkTriple(scratch); failed != "" {
			log.Warn().Str("path", scratch).Str("left", failed).Msg("Failed to remove temporary scratch database after layout repair")
		}
	}()
	deadline, err := snapshotDeadline(path)
	if err != nil {
		out.Failure = fmt.Sprintf("cannot determine size of %s: %s", path, cited(err))
		return out, nil
	}
	if err := timed(ctx, deadline, func(ctx context.Context) error { return guard.Snapshot(ctx, scratch, deadline) }); err != nil {
		out.Failure = fmt.Sprintf("cannot snapshot %s for repair: %s", path, cited(err))
		return out, nil
	}
	if failure := s.reshape(ctx, scratch); failure != "" {
		out.Failure = failure
		log.Error().Str("path", path).Str("reason", failure).Msg("Session database layout repair failed, database unchanged")
		return out, nil
	}
	// Compute promotion timeout from the reconciled copy size.
	promoteBy, err := snapshotDeadline(scratch)
	if err != nil {
		out.Failure = fmt.Sprintf("cannot determine size of %s: %s", scratch, cited(err))
		return out, nil
	}
	if err := timed(ctx, promoteBy, func(ctx context.Context) error { return guard.Promote(ctx, scratch, promoteBy) }); err != nil {
		out.Failure = "cannot write repaired copy over database (database unchanged): " + cited(err)
		log.Error().Err(err).Str("path", path).Msg("Failed to promote reconciled session database copy")
		return out, nil
	}
	out.Repaired, out.Strategy, out.JournalBefore = true, reconcileStrategy, before
	log.Warn().Str("path", path).Str("drift", why).Msg("Reconciled session database schema on temporary copy and promoted it atomically")
	s.restoreMode(ctx, guard.Conn(), path, before)
	return out, nil
}

// reshape applies declared schema changes to scratch in one transaction, verifies zero remaining drift,
// and confirms the copy opens cleanly.
func (s *store) reshape(ctx context.Context, scratch string) string {
	keys := s.indexedKeys()
	want, err := declare(ctx, keys...)
	if err != nil {
		return "cannot load declared schema: " + cited(err)
	}
	conn, done, err := repairConn(ctx, scratch, "mode=rw&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return "cannot open temporary copy (database unchanged): " + cited(err)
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
		return "cannot add missing tables or columns to temporary copy (database unchanged): " + driftWords(err)
	}
	why, err := s.lagging(ctx, scratch)
	switch {
	case err != nil:
		return "cannot inspect temporary copy after repair (database unchanged): " + driftWords(err)
	case why != "":
		return "temporary copy still has schema drift after repair (database unchanged): " + why
	}
	if verdict := opensCleanly(ctx, scratch); !verdict.Healthy() {
		return "repaired copy failed integrity check (database unchanged): " + verdict.Reason
	}
	return ""
}

// catchUp runs bounded integrity verification and lock-guarded additive schema reconciliation during browse.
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
	// If another icebath process opens the file, let it update the schema on reopen rather than mutating concurrently.
	if refused := ownerRefusal(path, reason); refused != nil {
		return false, refused
	}
	// Verify lock file writability non-blockingly before scanning.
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
		// Check whether an icebath owner appeared while waiting for or running the scan.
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
		// Reject if the database or WAL changed since integrity verification.
		if signatureOf(path) != vouched {
			return &fault.Drift{Text: fmt.Sprintf(changedText, path, reason)}
		}
		// Check both the database file and its parent directory because SQLite creates journal files beside it.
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
	log.Warn().Str("path", path).Str("drift", reason).Msg("Reconciled missing session database tables and columns during browse")
	return true, nil
}

// readOnlyRefused reports whether SQLite rejected a write due to read-only permissions.
func readOnlyRefused(err error) bool {
	if c, ok := code(err); ok && c&0xff == codeReadOnly {
		return true
	}
	return strings.Contains(message(err), "readonly")
}

// browseOwner returns a description of another running icebath process holding path,
// or an inspection error message if holder ownership could not be verified.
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

// icebathHolder reports whether pid belongs to an active icebath instance in scope or runs an icebath executable.
func icebathHolder(scope holdScope, pid int, argv []string) bool {
	return scope.live[pid] || len(argv) > 0 && icebathProgram(argv)
}

// ownerRefusal returns a Drift error if another icebath process opens path or holder verification failed.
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

// ownedDrift returns a Drift error marked Owned for an active icebath holder on path.
func ownedDrift(path, reason, holder string) error {
	return &fault.Drift{Text: fmt.Sprintf(ownedText, path, reason, holder), Owned: true}
}

// lagDamaged returns a corrupt StoreError describing both schema lag and integrity corruption on path.
func lagDamaged(path, detail string) error {
	return &fault.StoreError{Kind: fault.ErrCorrupt, Text: fmt.Sprintf(damagedLagText, path, detail)}
}

// verifyClean runs a bounded full integrity check before taking browse locks, latching corrupt files
// and caching slow signatures so repeated browse polls do not re-run timed-out scans.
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
		noteSlow(key, mark)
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

// integrityProblem runs full PRAGMA integrity_check(3) on path within b and returns up to three problems joined.
// Full check is required because quick_check misses index entries pointing to wrong keys.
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

// applyAdditive applies declared additive schema objects and verifies zero remaining drift inside one bounded transaction.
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

// maintenanceHeld acquires the maintenance file lock within BrowseReconcileBudget to exclude concurrent cleanup during browse catch-up.
func maintenanceHeld(ctx context.Context, path, reason string) (func(), error) {
	release, err := fsx.Lock(ctx, path+housekeepingLock, sessions.BrowseReconcileBudget)
	if err == nil {
		return release, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if timeout, busy := errors.AsType[*fsx.TimeoutError](err); busy {
		holder := "holder unknown"
		if timeout.Holder > 0 {
			holder = "owned by " + sqlitex.Describe(timeout.Holder)
		}
		return nil, &fault.Drift{Text: fmt.Sprintf(maintainingText, path, holder), Err: err}
	}
	return nil, &fault.Drift{Text: fmt.Sprintf(lockText, path, reason, maintenanceNoun, cited(err)), Err: err}
}

// underFirstOpen acquires the first-open lock (polling until budget + siblingGrace while locked by another process),
// failing if an active icebath owner or timeout is encountered.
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
				// Re-check drift because another process may have reconciled the schema before releasing the lock.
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

// takeFirstOpen tries to acquire the first-open lock without blocking and records this PID and purpose at offset 1.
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
