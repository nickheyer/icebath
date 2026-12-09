package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// integrityLease is the progress lease the integrity check takes from the startup watchdog, the longest one lease may be, and
	// integrityRenew is how often the check takes it again while it runs. The check reads the whole file with little use of the processor,
	// which the watchdog would otherwise read as a process that hangs
	integrityLease = 15 * time.Minute
	integrityRenew = time.Minute
	// integrityPace is the slowest read of the file and its write-ahead log, in bytes a second, that the renewals of the check's lease allow
	// for. A check that runs past that read is stuck, and the lease runs out so the watchdog sees it
	integrityPace = 1 << 20
	// integrityPhase names the integrity check to the startup watchdog
	integrityPhase = "sessions_unclean_integrity_check"
	// journalWait is how long the read of the journal mode waits for a connection that holds the database
	journalWait = time.Second
	// probeCopyWait is how long the copy that the write probe runs on waits for the process that writes to the database
	probeCopyWait = time.Second
	// copyWait is how long a copy of the database waits for a writer that holds it, when the caller gives no time of its own
	copyWait = 10 * time.Second
	// emergencyInfix names the emergency copies beside the database, emergencyKept is how many of the newest stay, and abandonedStaging
	// is the age past which the staging copy of one has no live writer and goes. A copy cut short by an ended process can't remove its
	// own staging copy, and each one is as large as the database
	emergencyInfix   = ".pre-update-emergency-"
	emergencyKept    = 2
	abandonedStaging = 2 * time.Hour
	// restoreWait is how long a restore waits for the connections that hold the snapshot or the database
	restoreWait = 10 * time.Second
	// headerLength is how many bytes of a database header hold the journal mode: the magic text, the page size and the two version marks
	headerLength = 20
)

// sequenced are the tables whose AUTOINCREMENT numbers a restore keeps from going back: the process epochs and the admission ledger.
// A number handed out once is never handed out again, also after a restore of an older snapshot
var sequenced = []string{"runtime_epochs", "admissions"}

// admin is the facet that runs the physical admin verbs on the store file: its holders, its health probes, its integrity and journal
// mode, the guard that keeps every other opener out, schema repair, copies, restores and the diagnosis the doctor reads
type admin struct{ s *store }

// earnsAdmin gives the store the Admin capability, because the admin facet answers the physical admin verbs
func (*store) earnsAdmin() {}

// Admin returns the facet that runs the physical admin verbs on the store file
func (s *store) Admin() sessions.Admin {
	return admin{s}
}

// file returns the database file the verbs act on: the file the store has open, otherwise the file the settings name
func (a admin) file() (string, error) {
	a.s.mu.Lock()
	path, open := a.s.path, a.s.db != nil
	a.s.mu.Unlock()
	if open {
		return path, nil
	}
	return a.s.file()
}

// asHolders returns the holders a scan found as the admin protocol names them
func asHolders(found []holder) []sessions.Holder {
	out := make([]sessions.Holder, len(found))
	for i, h := range found {
		out[i] = sessions.Holder{PID: h.pid, Target: h.target, Unsure: h.unsure}
	}
	return out
}

// HolderCount returns how many processes have the store file open, this process included, and false when the system can't count them
func (a admin) HolderCount() (int, bool) {
	path, err := a.file()
	if err != nil {
		return 0, false
	}
	return sqlitex.CountHolders(path)
}

// DeletedSidecars returns each process, this one included, that has a write-ahead log or a shared memory file of the store open whose
// name was removed or now names another file. A scan cut short gives what it found and logs why
func (a admin) DeletedSidecars() []sessions.Holder {
	path, err := a.file()
	if err != nil {
		log.Debug().Err(err).Msg("No session database file is known, so no process holding a removed log of it was looked for")
		return nil
	}
	return deletedSidecars(path)
}

// deletedSidecars returns the processes that hold a removed write-ahead log or shared memory file of the database at path
func deletedSidecars(path string) []sessions.Holder {
	found, problem := sqlitex.DeletedSidecarHolders(path)
	if problem != nil {
		log.Debug().Err(problem).Str("path", path).Msg("The scan for processes holding a removed log of the session database stopped early")
	}
	out := make([]sessions.Holder, len(found))
	for i, h := range found {
		out[i] = sessions.Holder{PID: h.PID, Target: h.Target}
	}
	return out
}

// ForeignHolders returns each other process that has the store file or one file beside it open. A file that is not known can't be
// scanned, so it gives one unsure holder that says why
func (a admin) ForeignHolders() []sessions.Holder {
	path, err := a.file()
	if err != nil {
		return []sessions.Holder{{Target: "the session database file is not known: " + cited(err), Unsure: true}}
	}
	return asHolders(foreignHolders(path))
}

// HeldRefusal returns why action may not run while other processes have the store file open, or nil when none does
func (a admin) HeldRefusal(action string, force bool) error {
	path, err := a.file()
	if err != nil {
		return err
	}
	return exclusive(action, path, force)
}

// LiveWriter reports whether another process may write to the store file. The store's own connections close first, because the probe
// that asks for the file alone counts them too. A file that is not known, or a store that could not close, counts as written to
func (a admin) LiveWriter(ctx context.Context) bool {
	path, err := a.file()
	if err != nil {
		return true
	}
	live := true
	if err := a.s.exclusively(func() error {
		live = liveWriter(ctx, path)
		return nil
	}); err != nil {
		log.Debug().Err(err).Str("path", path).Msg("The session store could not close its connections for the live writer check")
		return true
	}
	return live
}

// OpensCleanly probes whether the store file opens, passes the integrity check, reads every table and takes a write that it rolls back
func (a admin) OpensCleanly(ctx context.Context) sessions.Verdict {
	path, err := a.file()
	if err != nil {
		return sessions.Verdict{Reason: cited(err), Unavailable: true}
	}
	return opensCleanly(ctx, path)
}

// StructuralDamage reports whether the store file has damage outside its search indexes
func (a admin) StructuralDamage(ctx context.Context) bool {
	path, err := a.file()
	if err != nil {
		return false
	}
	return structuralDamage(ctx, path)
}

// Exclusive closes the store's own connections and takes the store file alone on one connection, which keeps every other opener out,
// in this process and in others, until release runs. Until then the reads and writes of this process wait for the store, so the caller
// runs no other verb of the store before release. Release runs once whatever the number of calls
func (a admin) Exclusive(ctx context.Context) (sessions.RepairGuard, func(), error) {
	path, err := a.file()
	if err != nil {
		return nil, nil, err
	}
	a.s.gate.Lock()
	if err := a.s.shut(); err != nil {
		a.s.gate.Unlock()
		return nil, nil, err
	}
	exclusion, release, err := exclusiveRepair(ctx, path)
	if err != nil {
		a.s.gate.Unlock()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, guardRefused(path, err)
	}
	var once sync.Once
	return repairGuard{exclusion: exclusion, path: path}, func() {
		once.Do(func() {
			release()
			a.s.gate.Unlock()
		})
	}, nil
}

// repairGuard runs operations on the connection that keeps every other opener out of the store file
type repairGuard struct {
	exclusion *sqlitex.Exclusion
	path      string
}

// CheckpointPassive copies the committed write-ahead log frames into the store file on the guarded connection, waiting for nobody
func (g repairGuard) CheckpointPassive(ctx context.Context) error {
	return translate(g.path, g.exclusion.Checkpoint(ctx))
}

// guardRefused returns the error for a guard that could not be taken on the database at path: contention when another connection has
// the file open, the store error of a failure SQLite raised, and contention with the failure in words otherwise
func guardRefused(path string, err error) error {
	if contended, ok := errors.AsType[*sqlitex.Contended](err); ok {
		return fault.Contention(contended.Error(), contended)
	}
	if translated := translate(path, err); errors.Is(translated, fault.ErrPersistence) {
		return translated
	}
	return fault.Contention(fmt.Sprintf("The session database at %s could not be taken alone: %s.", path, cited(err)), err)
}

// WriteHealth probes whether a write to the store file fails, and rolls the write back
func (a admin) WriteHealth(ctx context.Context, fixing bool) (sessions.Verdict, error) {
	path, err := a.file()
	if err != nil {
		return sessions.Verdict{}, err
	}
	return writeHealth(ctx, path, fixing)
}

// writeHealth probes whether a write to the database at path fails. While another connection writes to it, the probe's own write would
// be a second writer on the file, so it runs on a copy made through SQLite from a connection that can't write, and a copy that fails
// returns the store error. The store's own open connections count as such a writer, so a store in use is never held up by the probe.
// A file larger than sessions.WriteProbeLimit is not copied unless the caller is fixing it, and the verdict then carries the reason
// sessions.WriteProbeSkipped. A file nobody holds is probed in place
func writeHealth(ctx context.Context, path string, fixing bool) (sessions.Verdict, error) {
	if !liveWriter(ctx, path) {
		return opensCleanly(ctx, path), nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return sessions.Verdict{}, fileFailed(path, "measured for the write check", err)
	}
	if !fixing && info.Size() > sessions.WriteProbeLimit {
		return sessions.Verdict{Reason: sessions.WriteProbeSkipped}, nil
	}
	work, err := os.MkdirTemp("", "icebath-write-check-")
	if err != nil {
		return sessions.Verdict{}, fileFailed(path, "copied for the write check, because a private folder for the copy can't be made", err)
	}
	defer os.RemoveAll(work)
	probed := filepath.Join(work, filepath.Base(path))
	// The copy's connection counts as open on the file, so no raw read of the file's bytes in this process runs under it
	untrack := trackRepair(path)
	err = sqlitex.Copy(ctx, path, probed, probeCopyWait)
	untrack()
	if err != nil {
		return sessions.Verdict{}, copyFailed(path, err)
	}
	return opensCleanly(ctx, probed), nil
}

// fileFailed returns the store error for the database at path that the system refused while it was what: a full disk, or a file that
// can't be reached
func fileFailed(path, what string, err error) error {
	kind := fault.ErrUnavailable
	if diskFull(err) {
		kind = fault.ErrDiskFull
	}
	return &fault.StoreError{Kind: kind, Text: fmt.Sprintf("The session database at %s could not be %s: %s.", path, what, cited(err)), Err: err}
}

// copyFailed returns the store error for a copy of the database at path that failed: the error SQLite's failure translates to, the end
// of the caller's context as it is, and a failure that a later try may get past otherwise, such as a copy that gave up waiting for a
// writer
func copyFailed(path string, err error) error {
	if translated := translate(path, err); errors.Is(translated, fault.ErrPersistence) {
		return translated
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	kind := fault.ErrTransient
	if diskFull(err) {
		kind = fault.ErrDiskFull
	}
	return &fault.StoreError{Kind: kind, Text: fmt.Sprintf("The session database at %s could not be copied: %s", path,
		strs.Sentence(err.Error())), Err: err}
}

// IntegrityCheck runs the quick integrity check on the store file, which stops at deadline when deadline is above zero
func (a admin) IntegrityCheck(ctx context.Context, deadline time.Duration) string {
	path, err := a.file()
	if err != nil {
		return sessions.IntegrityFailed + ": " + cited(err)
	}
	return integrityCheck(ctx, path, deadline)
}

// integrityCheck runs PRAGMA quick_check(1) on the database at path, which stops at the first problem, and answers ok, the first problem,
// sessions.IntegrityAbsent for a file that is not there, which it never makes, IntegrityIncomplete with the deadline in seconds once the
// check ran past a deadline above zero, and IntegrityFailed with the error when the check could not run. The connection opens the way a
// store opens the file, because a read-only one can't read a write-ahead log without its shared memory, and the check writes nothing. A
// progress lease from the startup watchdog covers the check while it runs
func integrityCheck(ctx context.Context, path string, deadline time.Duration) string {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return sessions.IntegrityAbsent
	}
	bounded, cancel := ctx, context.CancelFunc(func() {})
	if deadline > 0 {
		bounded, cancel = context.WithTimeout(ctx, deadline)
	}
	defer cancel()
	conn, done, err := repairConn(bounded, path, "mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		return checkStopped(ctx, bounded, deadline, err)
	}
	defer done()
	// The lease covers the check on the open connection, as upstream installs it on the connection it opened
	stop := leaseWhile(ctx, integrityPhase, integrityBudget(path))
	defer stop()
	var first sql.NullString
	err = conn.QueryRowContext(bounded, "PRAGMA quick_check(1)").Scan(&first)
	switch {
	case errors.Is(err, sql.ErrNoRows) || err == nil && !first.Valid:
		return sessions.IntegrityFailed + ": no result"
	case err != nil:
		return checkStopped(ctx, bounded, deadline, err)
	}
	return first.String
}

// checkStopped words an integrity check that failed with err: one that ran past its deadline is incomplete, and any other failure, the end
// of the caller's own context too, is the error
func checkStopped(ctx, bounded context.Context, deadline time.Duration, err error) string {
	if deadline > 0 && ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
		return sessions.IntegrityIncomplete + ": exceeded " + strconv.FormatFloat(deadline.Seconds(), 'g', -1, 64) + "s"
	}
	return sessions.IntegrityFailed + ": " + cited(err)
}

// integrityBudget returns how long the check of the database at path may take: integrityLease, or the read of the file and its write-ahead
// log at integrityPace when that takes longer
func integrityBudget(path string) time.Duration {
	var size int64
	for _, file := range []string{path, path + "-wal"} {
		if info, err := os.Stat(file); err == nil {
			size += info.Size()
		}
	}
	return max(integrityLease, time.Duration(size/integrityPace)*time.Second)
}

// leaseWhile takes a progress lease for the phase from the startup watchdog that ctx carries, and takes it again every integrityRenew until
// most passed, the returned stop runs or ctx ends. Each lease ends at most when most passes, so work that hangs past the time it may take
// lets its lease run out and the watchdog sees the stall. Stop waits for the renewals to end. Without a watchdog in ctx it does nothing
func leaseWhile(ctx context.Context, phase string, most time.Duration) (stop func()) {
	watchdog := launch.StartupOf(ctx)
	if watchdog == nil {
		return func() {}
	}
	until := time.Now().Add(most)
	watchdog.Lease(most, phase)
	quit, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		ticker := time.NewTicker(integrityRenew)
		defer ticker.Stop()
		for {
			select {
			case <-quit:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				left := time.Until(until)
				if left <= 0 {
					return
				}
				watchdog.Lease(left, phase)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(quit)
			<-ended
		})
	}
}

// JournalMode returns the journal mode the store file reports, and false when it can't be read
func (a admin) JournalMode(ctx context.Context) (string, bool) {
	path, err := a.file()
	if err != nil {
		return "", false
	}
	return journalOf(ctx, path)
}

// journalOf reads the journal mode of the database at path with one PRAGMA journal_mode on a connection of its own that waits journalWait
// at most for another connection, and never makes the file. A failing disk read is tried again a few times. False when the mode can't be
// read
func journalOf(ctx context.Context, path string) (string, bool) {
	conn, done, err := repairConn(ctx, path, fmt.Sprintf("mode=rw&_pragma=busy_timeout(%d)", journalWait.Milliseconds()))
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("The journal mode of the session database could not be read")
		return "", false
	}
	defer done()
	mode, ok := diskMode(ctx, conn)
	return mode, ok && mode != ""
}

// SetJournalMode switches the store file to mode while no other process has it open, with the store's own connections closed
func (a admin) SetJournalMode(ctx context.Context, mode string, force bool) (string, string, error) {
	path, err := a.file()
	if err != nil {
		return "", "", err
	}
	var before, after string
	err = a.s.exclusively(func() error {
		var err error
		before, after, err = switchJournal(ctx, path, mode, force)
		return err
	})
	return before, after, err
}

// permanent returns a refusal of the fault family that trying again won't change, with the sentence the user reads
func permanent(text string, err error) error {
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: text, Err: err}
}

// switchJournal switches the database at path to the journal mode target, delete or wal, and returns the modes its header reported before
// and after. A file already in the mode returns that mode twice. It refuses, with fault.ErrPermanent, a file that is not there, a header
// that can't be read or that names no mode, wal on a file system shared with a virtual machine, and wal on a SQLite with the bug that
// resets a write-ahead log. A process holding the file refuses with fault.ErrContention, and force waives only what the holder scan
// could not inspect. The switch waits for nobody, so a connection that opened the file after the scan refuses it with contention and
// nothing changes. A header that disagrees with SQLite after the switch is refused too
func switchJournal(ctx context.Context, path, mode string, force bool) (string, string, error) {
	target := strings.ToLower(strings.TrimSpace(mode))
	if target != sqliteconfig.WAL && target != sqliteconfig.Delete {
		return "", "", permanent(fmt.Sprintf("The journal mode of %s can be switched to delete or wal, not to %q.", path, mode), nil)
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return "", "", permanent(fmt.Sprintf("There is no session database at %s, so there is nothing to switch.", path), err)
	} else if err != nil {
		return "", "", permanent(fmt.Sprintf("The session database at %s can't be read: %s.", path, cited(err)), err)
	}
	current, known, err := headerJournal(path)
	if err != nil {
		return "", "", permanent(fmt.Sprintf("The header of the session database at %s can't be read: %s.", path, cited(err)), err)
	}
	if !known {
		return "", "", permanent(fmt.Sprintf("The journal mode of %s was not switched, because %s, so it is not a session database that "+
			"icebath can switch.", path, current), nil)
	}
	if current == target {
		return current, current, nil
	}
	if target == sqliteconfig.WAL {
		if slices.Contains(fsx.VMKinds, fsx.MountKind(filepath.Dir(fsx.Resolved(path)))) {
			return "", "", permanent(fmt.Sprintf("The journal mode of %s was not switched to wal, because the file is on a file system shared "+
				"with a virtual machine, virtiofs or 9p, where the shared memory of a write-ahead log damages data without warning. Keep "+
				"the delete journal mode there, or move the database onto a disk of this computer.", path), nil)
		}
		if version := sqliteVersion(ctx); resetBug(version) {
			return "", "", permanent(fmt.Sprintf("The journal mode of %s was not switched to wal, because the SQLite in this icebath, version "+
				"%s, has the bug that resets a write-ahead log and loses writes under it. Update icebath first.", path,
				cmp.Or(version, "unknown")), nil)
		}
	}
	// A switch under a process that holds the file loses what that process has yet to write back
	if err := exclusive("Switching the journal mode", path, force); err != nil {
		return "", "", err
	}
	conn, done, err := repairConn(ctx, path, "mode=rw&_pragma=busy_timeout(0)")
	if err != nil {
		return "", "", permanent(fmt.Sprintf("The session database at %s can't be opened for the switch: %s.", path, cited(err)), err)
	}
	reported, err := setMode(ctx, conn, strings.ToUpper(target))
	done()
	if err != nil {
		if locked(err) {
			return "", "", fault.Contention(fmt.Sprintf("The journal mode of %s was not switched to %s, because another connection opened the "+
				"database after the check. Nothing was changed.", path, target), err)
		}
		return "", "", permanent(fmt.Sprintf("SQLite refused to switch the journal mode of %s to %s: %s.", path, target, cited(err)), err)
	}
	after, _, err := headerJournal(path)
	if err != nil {
		return "", "", permanent(fmt.Sprintf("The header of %s can't be read again after the switch: %s.", path, cited(err)), err)
	}
	if after != target {
		return "", "", permanent(fmt.Sprintf("SQLite reported the journal mode %s for %s, but the file header reads %s, so the switch did "+
			"not take.", cmp.Or(reported, "unknown"), path, after), nil)
	}
	return current, after, nil
}

// headerJournal reads the journal mode that the header of the database at path records, through the prober, so no lock that a
// connection of this process holds on the file drops: delete or wal with known set, and otherwise words for what the header holds. The
// error says why the header can't be read
func headerJournal(path string) (string, bool, error) {
	header, ok := probes.Read(path, 0, headerLength)
	if !ok {
		if _, err := os.Stat(path); err != nil {
			return "", false, err
		}
		return "", false, errors.New("it is not a regular file, or its first bytes can't be read")
	}
	if len(header) < headerLength || string(header[:16]) != "SQLite format 3\x00" {
		return "its header is not the header of an SQLite database", false, nil
	}
	switch {
	case header[18] == 1 && header[19] == 1:
		return sqliteconfig.Delete, true, nil
	case header[18] == 2 && header[19] == 2:
		return sqliteconfig.WAL, true, nil
	}
	return fmt.Sprintf("its header has the journal marks %d and %d, which name no journal mode", header[18], header[19]), false, nil
}

// sqliteVersion returns the version of the SQLite in this process, empty when it can't be read
func sqliteVersion(ctx context.Context) string {
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		return ""
	}
	defer db.Close()
	var version string
	if err := db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
		return ""
	}
	return version
}

// resetBug reports whether the SQLite version has the bug that resets a write-ahead log and loses the writes under it: every version from
// 3.7.0, which brought the log, up to 3.51.2, except the fixed 3.44.6 and 3.50.7 lines of 3.44 and 3.50. A version that does not read as
// numbers counts as one with the bug, so wal is never switched on under a SQLite nobody can vouch for
func resetBug(version string) bool {
	parts := strings.Split(strings.TrimSpace(version), ".")
	if len(parts) < 2 || len(parts) > 3 {
		return true
	}
	var at [3]int
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return true
		}
		at[i] = n
	}
	compare := func(other [3]int) int { return slices.Compare(at[:], other[:]) }
	safe := compare([3]int{3, 7, 0}) < 0 || compare([3]int{3, 51, 3}) >= 0 ||
		compare([3]int{3, 50, 7}) >= 0 && compare([3]int{3, 51, 0}) < 0 ||
		compare([3]int{3, 44, 6}) >= 0 && compare([3]int{3, 45, 0}) < 0
	return !safe
}

// RepairSchema repairs a damaged store file on a copy and writes the mended copy over it, with a forensic copy first when backup is set.
// The store's own connections are closed while it runs, and a file it mended forgets the damage the process latched for it
func (a admin) RepairSchema(ctx context.Context, backup bool) (sessions.Repaired, error) {
	path, err := a.file()
	if err != nil {
		return sessions.Repaired{}, err
	}
	var repaired sessions.Repaired
	err = a.s.exclusively(func() error {
		var err error
		repaired, err = a.s.surgery(ctx, path, backup, false)
		return err
	})
	if err == nil && repaired.Repaired {
		a.s.mended(path)
	}
	return repaired, err
}

// readFile runs fn on one connection of its own to the database at path that can't write and never makes the file, counted as open on
// the file for rawSafe until it closes
func readFile(path string, fn func(db *sql.DB) error) error {
	address, err := readOnly(path)
	if err != nil {
		return err
	}
	defer trackRepair(path)()
	db, err := sql.Open("sqlite", address)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return fn(db)
}

// SessionRows counts every session row of the store file, archived and hidden rows too, on a connection that can't write. A failed read
// returns its store error
func (a admin) SessionRows(ctx context.Context) (int64, error) {
	path, err := a.file()
	if err != nil {
		return 0, err
	}
	var count int64
	err = readFile(path, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&count)
	})
	if err != nil {
		return 0, translate(path, err)
	}
	return count, nil
}

// RowCounts returns how many session and message rows the store file has, read on a connection that can't write. False means the counts
// are not known: a file that is not there, that is not a session database or that can't be read, and never zero rows
func (a admin) RowCounts(ctx context.Context) (int64, int64, bool) {
	path, err := a.file()
	if err != nil || !fsx.IsFile(path) {
		return 0, 0, false
	}
	var rows, messages int64
	err = readFile(path, func(db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&rows); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&messages)
	})
	if err != nil {
		noteDamage(path, err)
		return 0, 0, false
	}
	return rows, messages, true
}

// ChangeStamp returns the newest modification time, in nanoseconds, of the store file and of its write-ahead log while the log holds a
// frame, which moves whenever a write lands and never for a read, and false when neither can be read
func (a admin) ChangeStamp() (int64, bool) {
	path, err := a.file()
	if err != nil {
		return 0, false
	}
	return changeStamp(path)
}

// walHeader is the length in bytes of the header that starts a write-ahead log. A log no longer than it holds no frame, so no write
const walHeader = 32

// changeStamp returns the newest modification time of the database at path and of its write-ahead log, and false when neither the
// database nor a log with a frame is there. A log that holds no frame counts for nothing: a connection that only reads makes an empty
// log when it opens a file in the wal journal mode, and one that can't write, such as the probes of the doctor, leaves that log behind
// when it closes, so the time of an empty log tells of a read and never of a write. A log whose frames were all copied into the
// database was written to when the frames landed, and the copy moved the database's own time
func changeStamp(path string) (int64, bool) {
	var newest int64
	found := false
	for _, member := range []string{path, path + "-wal"} {
		info, err := os.Stat(member)
		if err != nil || member != path && info.Size() <= walHeader {
			continue
		}
		if stamp := info.ModTime().UnixNano(); !found || stamp > newest {
			newest, found = stamp, true
		}
	}
	return newest, found
}

// BackupTo copies the store file into a new file at path through SQLite, as it stands at one moment while other connections go on
// writing it, waiting timeout at most for a writer that holds it, copyWait when timeout is zero or less. It reports whether the copy is
// whole, and the error says why not; a copy that failed is removed
func (a admin) BackupTo(ctx context.Context, path string, timeout time.Duration) (bool, error) {
	source, err := a.file()
	if err != nil {
		return false, err
	}
	if !fsx.IsFile(source) {
		return false, &fault.StoreError{Kind: fault.ErrUnavailable, Text: fmt.Sprintf("There is no session database at %s, so there is "+
			"nothing to copy.", source)}
	}
	if timeout <= 0 {
		timeout = copyWait
	}
	untrack := trackRepair(source)
	err = sqlitex.Copy(ctx, source, path, timeout)
	untrack()
	if err != nil {
		log.Warn().Err(err).Str("path", source).Str("copy", path).Msg("The copy of the session database failed")
		return false, copyFailed(source, err)
	}
	return true, nil
}

// Preflight publishes an emergency copy beside the store file, named for the moment and this process, and keeps the newest
// emergencyKept of them. The copy goes through SQLite to a staging name first, passes PRAGMA quick_check there and only then takes its
// name, so a copy cut short never looks whole, and staging copies older than abandonedStaging go first. A store file that is not there
// gives a Snapshot with a message and no path. A copy that fails, or fails its check, returns its error and keeps every earlier copy
func (a admin) Preflight(ctx context.Context) (sessions.Snapshot, error) {
	path, err := a.file()
	if err != nil {
		return sessions.Snapshot{}, err
	}
	if !fsx.IsFile(path) {
		return sessions.Snapshot{Message: fmt.Sprintf("There is no session database at %s yet, so no emergency copy was made.", path)}, nil
	}
	dir, prefix := filepath.Dir(path), filepath.Base(path)+emergencyInfix
	reclaimStaging(dir, prefix)
	at := time.Now().UTC()
	name := fmt.Sprintf("%s%s-%06dZ-%d", prefix, at.Format("2006-01-02T15-04-05"), at.Nanosecond()/1000, os.Getpid())
	destination, staged := filepath.Join(dir, name+".bak"), filepath.Join(dir, name+".partial")
	// The staging copy and the files SQLite keeps beside it go whatever happens, after the copy took its name or failed
	defer sqlitex.Remove(staged)
	untrack := trackRepair(path)
	err = sqlitex.Copy(ctx, path, staged, copyWait)
	untrack()
	if err != nil {
		log.Warn().Err(err).Str("path", path).Msg("The emergency copy of the session database failed, so the earlier copies were kept")
		return sessions.Snapshot{}, copyFailed(path, err)
	}
	if problem, err := quickCheck(ctx, staged); err != nil || problem != "" {
		reason := problem
		if err != nil {
			reason = cited(err)
		}
		log.Warn().Str("path", path).Str("reason", reason).Msg("The emergency copy of the session database failed its check, so the " +
			"earlier copies were kept")
		return sessions.Snapshot{}, &fault.StoreError{Kind: fault.ErrCorrupt, Text: fmt.Sprintf("The emergency copy of the session "+
			"database at %s failed its integrity check (%s), so it was removed and the earlier copies were kept.", path, reason), Err: err}
	}
	info, err := os.Stat(staged)
	if err != nil {
		return sessions.Snapshot{}, fileFailed(path, "copied for an emergency copy, because the copy can't be measured", err)
	}
	if err := fsx.Retry(func() error { return os.Rename(staged, destination) }); err != nil {
		return sessions.Snapshot{}, fileFailed(path, "copied for an emergency copy, because the copy can't take its name", err)
	}
	pruneEmergency(dir, prefix)
	return sessions.Snapshot{Path: destination, Bytes: info.Size()}, nil
}

// quickCheck runs PRAGMA quick_check on the private copy at path and returns its findings joined, empty when the copy is sound
func quickCheck(ctx context.Context, path string) (string, error) {
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		return "", err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return "", err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return "", err
	}
	found, err := collect(rows)
	if err != nil {
		return "", err
	}
	if len(found) == 1 && found[0] == "ok" {
		return "", nil
	}
	return strings.Join(found, "; "), nil
}

// reclaimStaging removes the staging copies of emergency copies in dir, and the journals beside them, that are older than
// abandonedStaging
func reclaimStaging(dir, prefix string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	horizon := time.Now().Add(-abandonedStaging)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) || !strings.Contains(entry.Name(), ".partial") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(horizon) {
			os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// pruneEmergency removes all but the emergencyKept newest emergency copies in dir, newest by name, which starts with the time
func pruneEmergency(dir, prefix string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var kept []string
	for _, entry := range entries {
		if name := entry.Name(); strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".bak") {
			kept = append(kept, name)
		}
	}
	slices.Sort(kept)
	slices.Reverse(kept)
	for _, stale := range kept[min(emergencyKept, len(kept)):] {
		if err := os.Remove(filepath.Join(dir, stale)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Err(err).Str("copy", stale).Msg("An old emergency copy of the session database could not be removed")
		}
	}
}

// VerifyFile checks a database file with no live store behind it: its size, its header, then a full integrity check, or a read of its
// schema for a file larger than limit, VerifyLimit when limit is zero
func (a admin) VerifyFile(ctx context.Context, path string, limit int64) sessions.Verified {
	return verifyFile(ctx, path, limit)
}

// verifyFile checks the database file at path with sqlitex.Check, which opens it through SQLite alone, so a connection of this process
// on the file keeps its locks. Valid is true only for a Good verdict: a file SQLite could not read at the moment is never valid, so
// nothing is restored over it or from it
func verifyFile(ctx context.Context, path string, limit int64) sessions.Verified {
	if limit == 0 {
		limit = sessions.VerifyLimit
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return sessions.Verified{Message: "There is no file at " + path + "."}
	}
	if err != nil {
		return sessions.Verified{Message: fmt.Sprintf("The file %s can't be measured: %s.", path, cited(err))}
	}
	out := sessions.Verified{Size: info.Size(), Sized: true}
	defer trackRepair(path)()
	verdict := sqlitex.Check(ctx, path, true, true, limit)
	out.Valid, out.Message = verdict.Valid == sqlitex.Good, strs.Sentence(verdict.Message)
	return out
}

// RestoreFrom writes the pages of the snapshot over the store file, keeping the file's identity, so processes that hold it read the
// restored pages. The snapshot is checked first and never changed. Epoch and admission numbers the store handed out are kept from going
// back: when the snapshot's are lower, a private copy of it with the numbers raised is restored instead. The store's own connections are
// closed while it runs, and the restored file forgets the damage the process latched for it. Before runs once, right before the store
// first changes, while the store file is held alone so no other writer can commit; when it fails, nothing is published. The bool reports
// whether the pages were restored, and the error says why not
func (a admin) RestoreFrom(ctx context.Context, snapshot string, before func() error) (bool, error) {
	path, err := a.file()
	if err != nil {
		return false, err
	}
	// The pages a restore copies are never checked on the way, so the snapshot is checked before anything else
	if checked := verifyFile(ctx, snapshot, 0); !checked.Valid {
		log.Error().Str("snapshot", snapshot).Str("reason", checked.Message).Msg("The session database was not restored, because the " +
			"snapshot did not pass its check")
		return false, permanent(fmt.Sprintf("The snapshot %s was not restored, because it did not pass its check: %s Nothing was changed.",
			snapshot, strs.Sentence(checked.Message)), nil)
	}
	var restored bool
	err = a.s.exclusively(func() error {
		var err error
		restored, err = restoreInto(ctx, path, snapshot, before)
		return err
	})
	if restored {
		a.s.mended(path)
	}
	return restored, err
}

// restoreInto restores the snapshot over the database at path with its numbers floored. Without before, SQLite writes the pages in place
// while other processes may hold the file, and replaces a file it can't write when nothing holds it. With before, the file is taken alone
// first, before runs, and the pages go over the file on that same connection. A file that is not there yet is made from a copy
func restoreInto(ctx context.Context, path, snapshot string, before func() error) (bool, error) {
	source, cleanup, err := floored(ctx, path, snapshot)
	if err != nil {
		return false, err
	}
	defer cleanup()
	if before == nil || !fsx.Lexists(path) {
		if before != nil {
			if err := before(); err != nil {
				return false, beforeFailed(path, err)
			}
		}
		if err := sqlitex.Restore(ctx, source, path, restoreWait); err != nil {
			return false, restoreFailed(path, err)
		}
		return true, nil
	}
	var pages int64
	if err := readFile(source, func(db *sql.DB) error { return db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages) }); err != nil {
		return false, restoreFailed(path, err)
	}
	if pages < 2 {
		return false, permanent(fmt.Sprintf("The snapshot %s holds no table, so it was not restored. Nothing was changed.", snapshot), nil)
	}
	exclusion, release, err := exclusiveRepair(ctx, path)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, guardRefused(path, err)
	}
	defer release()
	if err := before(); err != nil {
		return false, beforeFailed(path, err)
	}
	if err := exclusion.Promote(ctx, source, restoreWait); err != nil {
		log.Error().Err(err).Str("path", path).Msg("The snapshot could not be written over the session database")
		return false, restoreFailed(path, err)
	}
	sqlitex.Carry(source, path)
	return true, nil
}

// beforeFailed returns the refusal for a restore whose before step failed with err, which stays in the chain
func beforeFailed(path string, err error) error {
	log.Error().Err(err).Str("path", path).Msg("The restore of the session database stopped before it changed anything")
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: fmt.Sprintf("The restore over the session database at %s stopped before it "+
		"changed anything, so nothing was restored: %s", path, strs.Sentence(err.Error())), Err: err}
}

// restoreFailed returns the store error for a restore over the database at path that failed with err
func restoreFailed(path string, err error) error {
	if translated := translate(path, err); errors.Is(translated, fault.ErrPersistence) {
		return translated
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: fmt.Sprintf("The snapshot was not restored over the session database at %s: %s",
		path, strs.Sentence(err.Error())), Err: err}
}

// floored returns the file to restore over the database at path: the snapshot itself while its epoch and admission numbers reach those the
// database handed out, and otherwise a private copy of it in a folder beside the database with those numbers raised, so a restore never
// hands a number out again. The snapshot is never changed. A database whose numbers can't be read refuses the restore. The cleanup
// removes the copy
func floored(ctx context.Context, path, snapshot string) (string, func(), error) {
	none := func() {}
	want, err := sequences(ctx, path)
	if err != nil {
		return "", none, floorRefused(path, err)
	}
	have, err := sequences(ctx, snapshot)
	if err != nil {
		return "", none, permanent(fmt.Sprintf("The epoch and admission numbers of the snapshot %s can't be read, so it was not restored: %s.",
			snapshot, cited(err)), err)
	}
	raise := map[string]int64{}
	for _, table := range sequenced {
		if want[table] > have[table] {
			raise[table] = want[table]
		}
	}
	if len(raise) == 0 {
		return snapshot, none, nil
	}
	work, err := os.MkdirTemp(filepath.Dir(path), ".restore-numbers-")
	if err != nil {
		return "", none, fileFailed(path, "restored, because a private folder for the snapshot copy can't be made beside it", err)
	}
	cleanup := func() { os.RemoveAll(work) }
	staged := filepath.Join(work, filepath.Base(path))
	if err := sqlitex.Copy(ctx, snapshot, staged, restoreWait); err != nil {
		cleanup()
		return "", none, copyFailed(snapshot, err)
	}
	// The copy restored in place of the snapshot carries its permissions, as the snapshot itself would
	sqlitex.Carry(snapshot, staged)
	if err := raiseSequences(ctx, staged, raise); err != nil {
		cleanup()
		return "", none, err
	}
	return staged, cleanup, nil
}

// sequences reads the AUTOINCREMENT numbers of the sequenced tables of the database at path on a connection that can't write. A file
// that is not there, and a file without the sequence table, has none
func sequences(ctx context.Context, path string) (map[string]int64, error) {
	found := map[string]int64{}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return found, nil
	}
	err := readFile(path, func(db *sql.DB) error {
		var present int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence'`).
			Scan(&present); err != nil || present == 0 {
			return err
		}
		rows, err := db.QueryContext(ctx, `SELECT name, seq FROM sqlite_sequence WHERE name IN (?, ?)`, sequenced[0], sequenced[1])
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			var seq sql.NullInt64
			if err := rows.Scan(&name, &seq); err != nil {
				return err
			}
			found[name] = max(found[name], seq.Int64)
		}
		return rows.Err()
	})
	return found, err
}

// raiseSequences raises the AUTOINCREMENT numbers of the private copy at path to the numbers in raise, in one transaction. A copy without
// the sequence table can't keep them, so it is refused
func raiseSequences(ctx context.Context, path string, raise map[string]int64) error {
	conn, done, err := repairConn(ctx, path, "mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		return copyFailed(path, err)
	}
	defer done()
	var present int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence'`).
		Scan(&present); err != nil {
		return copyFailed(path, err)
	}
	if present == 0 {
		return permanent("The snapshot has no table of epoch and admission numbers, so restoring it would hand out numbers the session "+
			"database already handed out. It was not restored. Use Rescue in /storage to copy its sessions into a separate new database.", nil)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return copyFailed(path, err)
	}
	defer tx.Rollback()
	for _, table := range sequenced {
		floor, ok := raise[table]
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_sequence (name, seq) SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence `+
			`WHERE name = ?)`, table, floor, table); err != nil {
			return copyFailed(path, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sqlite_sequence SET seq = MAX(seq, ?) WHERE name = ?`, floor, table); err != nil {
			return copyFailed(path, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return copyFailed(path, err)
	}
	return nil
}

// floorRefused returns the refusal for the database at path when its epoch numbers can't be read: a restore in place over it could hand a
// number out again, so the rescue into a separate new database is the way to take its sessions out. Its kind is the kind of the failure
func floorRefused(path string, err error) error {
	kind, reason := fault.ErrPermanent, ""
	if translated, ok := errors.AsType[*fault.StoreError](translate(path, err)); ok && translated.Kind != nil {
		kind, reason = translated.Kind, translated.Reason
	}
	return &fault.StoreError{Kind: kind, Text: fmt.Sprintf("The epoch numbers of the session database at %s can't be read, so a restore in "+
		"place over it is refused, because it could hand an epoch number out again. Use Rescue in /storage to copy its sessions into a "+
		"separate new database instead.", path), Reason: reason, Err: err}
}

// EpochFloor returns the highest runtime epoch number the store file handed out, read from its sequence table on a connection that can't
// write. A file that is not there, or that has no epoch number yet, gives 0
func (a admin) EpochFloor(ctx context.Context) (int64, error) {
	path, err := a.file()
	if err != nil {
		return 0, err
	}
	found, err := sequences(ctx, path)
	if err != nil {
		return 0, floorRefused(path, err)
	}
	return found["runtime_epochs"], nil
}

// RecoverTranscripts copies the readable transcripts of the damaged database at source into the new file output, or with
// recovery.Inspect reports which tables are readable, and never opens or changes source itself
func (a admin) RecoverTranscripts(ctx context.Context, source, output string, recovery sessions.Recovery) (map[string]any, error) {
	doc, _, err := a.s.rescueTranscripts(ctx, source, output, recovery)
	return doc, err
}

// LedgerRows reports whether the database file at path has rows in the runtime ledgers: the admission ledger or the worker executions. A
// file that is not there, has neither table or can't be read has none, which the log tells for a failed read
func (a admin) LedgerRows(ctx context.Context, path string) (bool, error) {
	if !fsx.IsFile(path) {
		return false, nil
	}
	var rows bool
	err := readFile(path, func(db *sql.DB) error {
		for _, table := range []string{"admissions", "worker_executions"} {
			var present int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&present); err != nil {
				return err
			}
			if present == 0 {
				continue
			}
			if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+`)`).Scan(&rows); err != nil || rows {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		log.Debug().Err(err).Str("path", path).Msg("The runtime ledgers of the database could not be read, so it counts as having no rows in them")
		return false, nil
	}
	return rows, nil
}

// LedgerTable reports whether the database file at path has the admission ledger table, read on a connection that can't write and never
// changes the file. A file that can't be read fails with its store error, fault.ErrCorrupt for one that is not a database
func (a admin) LedgerTable(ctx context.Context, path string) (bool, error) {
	var present int
	err := readFile(path, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'admissions'`).Scan(&present)
	})
	if err != nil {
		return false, translate(path, err)
	}
	return present > 0, nil
}

// Diagnose runs the doctor checks on the store file and returns what they found in one record. The holder scans and the change stamp open
// nothing and always run. While a process holds a removed log of the file, a connection on the file would be one more opener of the new
// generation, so nothing else runs; and a file that is not there answers the quick check with sessions.IntegrityAbsent and runs nothing
// else either. Otherwise the quick check runs with the request's deadline, then the journal mode, the write probe, which copies a store
// another process writes to and skips that copy above sessions.WriteProbeLimit unless the request fixes the store, and the structural
// damage check. The profile in the request must exist; the checks cover the whole store file, which holds every profile
func (a admin) Diagnose(ctx context.Context, request *sessionsv1.DiagnoseRequest) (*sessionsv1.Diagnosis, error) {
	if _, err := a.s.config.Of(request.GetProfile()); err != nil {
		return nil, err
	}
	path, err := a.file()
	if err != nil {
		return nil, err
	}
	out := &sessionsv1.Diagnosis{}
	for _, h := range asHolders(foreignHolders(path)) {
		out.Holders = append(out.Holders, storeHolder(h))
	}
	for _, h := range deletedSidecars(path) {
		out.DeletedSidecars = append(out.DeletedSidecars, storeHolder(h))
	}
	count, known := sqlitex.CountHolders(path)
	out.HolderCount, out.HolderCountKnown = int32(count), known
	out.ChangeStamp, out.ChangeStampKnown = changeStamp(path)
	if len(out.DeletedSidecars) > 0 {
		return out, nil
	}
	out.QuickCheck = integrityCheck(ctx, path, time.Duration(request.GetDeadlineSeconds())*time.Second)
	if out.QuickCheck == sessions.IntegrityAbsent {
		return out, nil
	}
	out.JournalMode, _ = journalOf(ctx, path)
	verdict, err := writeHealth(ctx, path, request.GetShouldFix())
	if err != nil {
		// A copy for the probe that failed is a probe that could not run, which the record says with the reason
		verdict = sessions.Verdict{Reason: cited(err), Unavailable: true}
	}
	out.WriteHealth, out.WriteHealthy, out.WriteUnavailable = verdict.Reason, verdict.Healthy(), verdict.Unavailable
	out.StructuralDamage = structuralDamage(ctx, path)
	return out, nil
}

// storeHolder returns a holder as the diagnosis carries it
func storeHolder(h sessions.Holder) *sessionsv1.StoreHolder {
	return &sessionsv1.StoreHolder{Pid: int32(h.PID), Target: h.Target, Unsure: h.Unsure}
}

// Deferral is the record that the background rebuild of detached search indexes keeps while other processes holding the database make it
// wait: how many times it waited, the processes left holding the file, how many waits in a row the same processes held it through, and
// whether that makes waiting for them futile, so only those processes need to quit
type Deferral struct {
	Attempts        int64
	Holders         []int
	HoldersAttempts int64
	Futile          bool
}

// RebuildDeferral reads, on a connection that can't write, whether the search indexes of the database at path are detached after damage,
// and the record of the rebuild that waits for other processes, nil when none waits. A file that is not there, or that has no tables yet,
// has neither. A record that does not read still counts as a waiting rebuild, with its counts unknown
func RebuildDeferral(ctx context.Context, path string) (bool, *Deferral, error) {
	if !fsx.IsFile(path) {
		return false, nil, nil
	}
	var detached bool
	var raw string
	var waiting bool
	err := readFile(path, func(db *sql.DB) error {
		var err error
		if _, detached, err = meta(ctx, db, staleKey); err != nil {
			return err
		}
		raw, waiting, err = meta(ctx, db, deferralKey)
		return err
	})
	if err != nil {
		if notBuilt(err) {
			return false, nil, nil
		}
		return false, nil, translate(path, err)
	}
	if !waiting {
		return detached, nil, nil
	}
	var record deferral
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return detached, &Deferral{}, nil
	}
	return detached, &Deferral{Attempts: record.Attempts, Holders: record.Holders, HoldersAttempts: record.HoldersAttempts,
		Futile: record.Futile}, nil
}

// ReadPool is how the readers of one database file did in this process while a store had it open: the reads, those that found every
// reader busy and waited, those that were called off while they waited, the time the waits took and the longest of them, and the readers
// in use now, at most at once and at most allowed
type ReadPool struct {
	Path                   string
	Reads, Waits, Unserved int64
	Waited, Longest        time.Duration
	InUse, Peak, Cap       int
}

// readPoolStats returns how the readers of each database file a store of this process has open did, by the file's path with its links
// followed. It makes no budget, so a file no store has open has no entry
func readPoolStats() map[string]poolStats {
	budgets.Lock()
	defer budgets.Unlock()
	counts := make(map[string]poolStats, len(budgets.all))
	for key, b := range budgets.all {
		counts[key] = b.stats()
	}
	return counts
}

// ReadPools returns how the readers of each database file a store of this process has open did, sorted by path
func ReadPools() []ReadPool {
	counts := readPoolStats()
	out := make([]ReadPool, 0, len(counts))
	for _, path := range slices.Sorted(maps.Keys(counts)) {
		c := counts[path]
		out = append(out, ReadPool{Path: path, Reads: c.Reads, Waits: c.Waits, Unserved: c.Unserved, Waited: c.Waited, Longest: c.Longest,
			InUse: c.InUse, Peak: c.Peak, Cap: c.Cap})
	}
	return out
}
