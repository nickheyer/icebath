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

	"github.com/lotekrelay/icebath/v2/internal/launch"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// integrityLease caps each watchdog lease for the integrity check, and integrityRenew is the renewal interval.
	// The check is I/O-bound with low CPU usage, which the watchdog would otherwise flag as stalled.
	integrityLease = 15 * time.Minute
	integrityRenew = time.Minute
	// integrityPace is the minimum expected throughput (bytes/sec) across the database and WAL before lease renewal stops.
	integrityPace = 1 << 20
	// integrityPhase identifies the integrity check to the startup watchdog.
	integrityPhase = "sessions_unclean_integrity_check"
	// journalWait bounds how long journal mode reads wait for concurrent database locks.
	journalWait = time.Second
	// probeCopyWait bounds how long write probe copies wait for an active writer.
	probeCopyWait = time.Second
	// copyWait is the default writer wait timeout when BackupTo receives a non-positive timeout.
	copyWait = 10 * time.Second
	// emergencyInfix names emergency backup files, emergencyKept caps retained backups, and abandonedStaging is the TTL for orphaned staging files.
	emergencyInfix   = ".pre-update-emergency-"
	emergencyKept    = 2
	abandonedStaging = 2 * time.Hour
	// restoreWait bounds how long RestoreFrom waits for locks on the snapshot or database.
	restoreWait = 10 * time.Second
	// headerLength is the byte count of the SQLite header prefix containing magic bytes, page size, and journal mode flags.
	headerLength = 20
)

// sequenced lists AUTOINCREMENT tables with sequence values that must not regress across snapshot restores.
var sequenced = []string{"runtime_epochs", "admissions"}

// admin implements physical store administration: lock inspection, health probes, integrity checks, journal mode switching, schema repair, backups, restores, and diagnostics.
type admin struct{ s *store }

// earnsAdmin enables the Admin capability backed by admin.
func (*store) earnsAdmin() {}

// Admin returns the physical store administration facet.
func (s *store) Admin() sessions.Admin {
	return admin{s}
}

// file returns the open database path or falls back to the configured path.
func (a admin) file() (string, error) {
	a.s.mu.Lock()
	path, open := a.s.path, a.s.db != nil
	a.s.mu.Unlock()
	if open {
		return path, nil
	}
	return a.s.file()
}

// asHolders converts lock probe holders into sessions.Holder values.
func asHolders(found []holder) []sessions.Holder {
	out := make([]sessions.Holder, len(found))
	for i, h := range found {
		out[i] = sessions.Holder{PID: h.pid, Target: h.target, Unsure: h.unsure}
	}
	return out
}

// HolderCount returns the number of processes holding the store file open (including this one), or false if unavailable.
func (a admin) HolderCount() (int, bool) {
	path, err := a.file()
	if err != nil {
		return 0, false
	}
	return sqlitex.CountHolders(path)
}

// DeletedSidecars returns processes with open handles to deleted or replaced WAL/SHM sidecar files, logging truncated scans.
func (a admin) DeletedSidecars() []sessions.Holder {
	path, err := a.file()
	if err != nil {
		log.Debug().Err(err).Msg("Skipped deleted sidecar scan: session database path is unknown")
		return nil
	}
	return deletedSidecars(path)
}

// deletedSidecars lists processes with open handles to deleted WAL or SHM sidecar files for path.
func deletedSidecars(path string) []sessions.Holder {
	found, problem := sqlitex.DeletedSidecarHolders(path)
	if problem != nil {
		log.Debug().Err(problem).Str("path", path).Msg("Deleted sidecar scan for session database stopped early")
	}
	out := make([]sessions.Holder, len(found))
	for i, h := range found {
		out[i] = sessions.Holder{PID: h.PID, Target: h.Target}
	}
	return out
}

// ForeignHolders lists other processes holding the store file or sidecars open, or an unsure entry if the path is unknown.
func (a admin) ForeignHolders() []sessions.Holder {
	path, err := a.file()
	if err != nil {
		return []sessions.Holder{{Target: "session database path is unknown: " + cited(err), Unsure: true}}
	}
	return asHolders(foreignHolders(path))
}

// HeldRefusal returns an error blocking action while external processes have the store file open, or nil if clear.
func (a admin) HeldRefusal(action string, force bool) error {
	path, err := a.file()
	if err != nil {
		return err
	}
	return exclusive(action, path, force)
}

// LiveWriter reports whether another process may write to the store file. Local handles are closed first, and unknown paths or close failures report true.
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
		log.Debug().Err(err).Str("path", path).Msg("Failed to close session store connections before live writer check")
		return true
	}
	return live
}

// OpensCleanly checks whether the store opens, passes integrity check, queries tables, and rolls back a probe write.
func (a admin) OpensCleanly(ctx context.Context) sessions.Verdict {
	path, err := a.file()
	if err != nil {
		return sessions.Verdict{Reason: cited(err), Unavailable: true}
	}
	return opensCleanly(ctx, path)
}

// StructuralDamage reports whether the store file has corruption outside its FTS search indexes.
func (a admin) StructuralDamage(ctx context.Context) bool {
	path, err := a.file()
	if err != nil {
		return false
	}
	return structuralDamage(ctx, path)
}

// Exclusive closes local connections and acquires an exclusive database lock until the returned release function runs (idempotent).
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

// repairGuard exposes operations on an exclusively locked database connection.
type repairGuard struct {
	exclusion *sqlitex.Exclusion
	path      string
}

// CheckpointPassive checkpoints WAL frames into the database on the exclusive connection without blocking.
func (g repairGuard) CheckpointPassive(ctx context.Context) error {
	return translate(g.path, g.exclusion.Checkpoint(ctx))
}

// guardRefused maps an exclusive lock failure into fault.Contention or a translated persistence error.
func guardRefused(path string, err error) error {
	if contended, ok := errors.AsType[*sqlitex.Contended](err); ok {
		return fault.Contention(contended.Error(), contended)
	}
	if translated := translate(path, err); errors.Is(translated, fault.ErrPersistence) {
		return translated
	}
	return fault.Contention(fmt.Sprintf("Could not acquire exclusive lock on session database at %s: %s.", path, cited(err)), err)
}

// WriteHealth probes whether writing to the store succeeds and rolls back the test write.
func (a admin) WriteHealth(ctx context.Context, fixing bool) (sessions.Verdict, error) {
	path, err := a.file()
	if err != nil {
		return sessions.Verdict{}, err
	}
	return writeHealth(ctx, path, fixing)
}

// writeHealth probes writes on path directly when unheld, or via an SQLite copy when locked by another writer (skipping files above WriteProbeLimit unless fixing).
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
		return sessions.Verdict{}, fileFailed(path, "copied for the write check because a temp directory could not be created", err)
	}
	defer os.RemoveAll(work)
	probed := filepath.Join(work, filepath.Base(path))
	// Copying retains an open connection on path so raw file reads in this process do not run concurrently.
	untrack := trackRepair(path)
	err = sqlitex.Copy(ctx, path, probed, probeCopyWait)
	untrack()
	if err != nil {
		return sessions.Verdict{}, copyFailed(path, err)
	}
	return opensCleanly(ctx, probed), nil
}

// fileFailed wraps OS errors (disk full or unreachable) into a StoreError.
func fileFailed(path, what string, err error) error {
	kind := fault.ErrUnavailable
	if diskFull(err) {
		kind = fault.ErrDiskFull
	}
	return &fault.StoreError{Kind: kind, Text: fmt.Sprintf("The session database at %s could not be %s: %s.", path, what, cited(err)), Err: err}
}

// copyFailed maps SQLite backup/copy failures to StoreError or context errors.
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

// IntegrityCheck runs PRAGMA quick_check(1), stopping at deadline if positive.
func (a admin) IntegrityCheck(ctx context.Context, deadline time.Duration) string {
	path, err := a.file()
	if err != nil {
		return sessions.IntegrityFailed + ": " + cited(err)
	}
	return integrityCheck(ctx, path, deadline)
}

// integrityCheck runs PRAGMA quick_check(1) on path under a watchdog progress lease without creating missing files.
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
	// Renewing the watchdog lease on the open connection matches upstream behavior.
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

// checkStopped formats integrity check errors as IntegrityIncomplete on deadline timeout or IntegrityFailed otherwise.
func checkStopped(ctx, bounded context.Context, deadline time.Duration, err error) string {
	if deadline > 0 && ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
		return sessions.IntegrityIncomplete + ": exceeded " + strconv.FormatFloat(deadline.Seconds(), 'g', -1, 64) + "s"
	}
	return sessions.IntegrityFailed + ": " + cited(err)
}

// integrityBudget computes the maximum duration for checking the database and its WAL at integrityPace.
func integrityBudget(path string) time.Duration {
	var size int64
	for _, file := range []string{path, path + "-wal"} {
		if info, err := os.Stat(file); err == nil {
			size += info.Size()
		}
	}
	return max(integrityLease, time.Duration(size/integrityPace)*time.Second)
}

// leaseWhile acquires a watchdog progress lease for phase and renews it periodically until most elapses, stop is called, or ctx cancels.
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

// JournalMode returns the database journal mode and whether it was readable.
func (a admin) JournalMode(ctx context.Context) (string, bool) {
	path, err := a.file()
	if err != nil {
		return "", false
	}
	return journalOf(ctx, path)
}

// journalOf queries PRAGMA journal_mode on path without creating the file, retrying transient I/O errors.
func journalOf(ctx context.Context, path string) (string, bool) {
	conn, done, err := repairConn(ctx, path, fmt.Sprintf("mode=rw&_pragma=busy_timeout(%d)", journalWait.Milliseconds()))
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Failed to read session database journal mode")
		return "", false
	}
	defer done()
	mode, ok := diskMode(ctx, conn)
	return mode, ok && mode != ""
}

// SetJournalMode switches the store file journal mode while no other process has it open.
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

// permanent wraps non-retryable StoreError values with a user-facing message.
func permanent(text string, err error) error {
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: text, Err: err}
}

// switchJournal changes path to target ("delete" or "wal"), validating headers, filesystem compatibility, SQLite version, and exclusive access.
func switchJournal(ctx context.Context, path, mode string, force bool) (string, string, error) {
	target := strings.ToLower(strings.TrimSpace(mode))
	if target != sqliteconfig.WAL && target != sqliteconfig.Delete {
		return "", "", permanent(fmt.Sprintf("%s journal mode can only be switched to delete or wal, not %q.", path, mode), nil)
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return "", "", permanent(fmt.Sprintf("No session database exists at %s to switch.", path), err)
	} else if err != nil {
		return "", "", permanent(fmt.Sprintf("Session database at %s could not be accessed: %s.", path, cited(err)), err)
	}
	current, known, err := headerJournal(path)
	if err != nil {
		return "", "", permanent(fmt.Sprintf("Could not read header of session database at %s: %s.", path, cited(err)), err)
	}
	if !known {
		return "", "", permanent(fmt.Sprintf("Did not switch %s journal mode because %s, so it is not a session database that icebath can switch.", path, current), nil)
	}
	if current == target {
		return current, current, nil
	}
	if target == sqliteconfig.WAL {
		if slices.Contains(fsx.VMKinds, fsx.MountKind(filepath.Dir(fsx.Resolved(path)))) {
			return "", "", permanent(fmt.Sprintf("Did not switch %s to wal because the filesystem is shared with a virtual machine (virtiofs or 9p), where WAL shared memory causes silent corruption. Use delete mode or move the database to local storage.", path), nil)
		}
		if version := sqliteVersion(ctx); resetBug(version) {
			return "", "", permanent(fmt.Sprintf("Did not switch %s to wal because SQLite version %s has the WAL reset bug that can lose data. Update icebath first.", path, cmp.Or(version, "unknown")), nil)
		}
	}
	// Switching while another process locks the file risks losing unflushed writes from that process.
	if err := exclusive("Switching journal mode", path, force); err != nil {
		return "", "", err
	}
	conn, done, err := repairConn(ctx, path, "mode=rw&_pragma=busy_timeout(0)")
	if err != nil {
		return "", "", permanent(fmt.Sprintf("Could not open session database at %s for journal mode switch: %s.", path, cited(err)), err)
	}
	reported, err := setMode(ctx, conn, strings.ToUpper(target))
	done()
	if err != nil {
		if locked(err) {
			return "", "", fault.Contention(fmt.Sprintf("Did not switch %s journal mode to %s because another connection opened it concurrently. Nothing changed.", path, target), err)
		}
		return "", "", permanent(fmt.Sprintf("SQLite refused to switch %s journal mode to %s: %s.", path, target, cited(err)), err)
	}
	after, _, err := headerJournal(path)
	if err != nil {
		return "", "", permanent(fmt.Sprintf("Could not verify %s header after journal mode switch: %s.", path, cited(err)), err)
	}
	if after != target {
		return "", "", permanent(fmt.Sprintf("SQLite reported journal mode %s for %s, but the file header contains %s, so the switch failed.", cmp.Or(reported, "unknown"), path, after), nil)
	}
	return current, after, nil
}

// headerJournal inspects the database header via probes without dropping local locks, returning delete or wal when known, or a diagnostic description.
func headerJournal(path string) (string, bool, error) {
	header, ok := probes.Read(path, 0, headerLength)
	if !ok {
		if _, err := os.Stat(path); err != nil {
			return "", false, err
		}
		return "", false, errors.New("not a regular file or its header cannot be read")
	}
	if len(header) < headerLength || string(header[:16]) != "SQLite format 3\x00" {
		return "its header is not a valid SQLite database header", false, nil
	}
	switch {
	case header[18] == 1 && header[19] == 1:
		return sqliteconfig.Delete, true, nil
	case header[18] == 2 && header[19] == 2:
		return sqliteconfig.WAL, true, nil
	}
	return fmt.Sprintf("its header has unrecognized journal flags %d and %d", header[18], header[19]), false, nil
}

// sqliteVersion returns the linked SQLite version string, or empty if unreadable.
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

// resetBug reports whether version falls in the affected WAL-reset bug range (3.7.0-3.51.2, excluding 3.44.6+ and 3.50.7+), treating unparseable versions conservatively as affected.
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

// RepairSchema repairs a damaged store file on a copy, swaps it in while local connections are closed, and clears cached corruption state.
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

// readFile opens a read-only SQLite connection to path without creating it and runs fn under open handle tracking.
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

// SessionRows counts all session rows (including archived and hidden) on a read-only connection.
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

// RowCounts returns total session and message counts on a read-only connection, or false if the file is missing, invalid, or unreadable.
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

// ChangeStamp returns the latest mtime (in nanoseconds) across the database and WAL when non-empty, or false if neither exists.
func (a admin) ChangeStamp() (int64, bool) {
	path, err := a.file()
	if err != nil {
		return 0, false
	}
	return changeStamp(path)
}

// walHeader is the byte length of a WAL file header. Files at or below this length contain zero frames.
const walHeader = 32

// changeStamp returns the newest mtime between the database and any non-empty WAL file (empty WAL files created by readers are ignored).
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

// BackupTo creates a consistent SQLite backup at path within timeout (defaulting to copyWait), deleting incomplete targets on failure.
func (a admin) BackupTo(ctx context.Context, path string, timeout time.Duration) (bool, error) {
	source, err := a.file()
	if err != nil {
		return false, err
	}
	if !fsx.IsFile(source) {
		return false, &fault.StoreError{Kind: fault.ErrUnavailable, Text: fmt.Sprintf("No session database exists at %s to copy.", source)}
	}
	if timeout <= 0 {
		timeout = copyWait
	}
	untrack := trackRepair(source)
	err = sqlitex.Copy(ctx, source, path, timeout)
	untrack()
	if err != nil {
		log.Warn().Err(err).Str("path", source).Str("copy", path).Msg("Session database backup failed")
		return false, copyFailed(source, err)
	}
	return true, nil
}

// Preflight writes and verifies an emergency backup alongside the database, pruning old staging files and retaining up to emergencyKept backups.
func (a admin) Preflight(ctx context.Context) (sessions.Snapshot, error) {
	path, err := a.file()
	if err != nil {
		return sessions.Snapshot{}, err
	}
	if !fsx.IsFile(path) {
		return sessions.Snapshot{Message: fmt.Sprintf("No session database exists at %s yet, so no emergency backup was created.", path)}, nil
	}
	dir, prefix := filepath.Dir(path), filepath.Base(path)+emergencyInfix
	reclaimStaging(dir, prefix)
	at := time.Now().UTC()
	name := fmt.Sprintf("%s%s-%06dZ-%d", prefix, at.Format("2006-01-02T15-04-05"), at.Nanosecond()/1000, os.Getpid())
	destination, staged := filepath.Join(dir, name+".bak"), filepath.Join(dir, name+".partial")
	// Clean up temporary staging files regardless of whether promotion succeeds or fails.
	defer sqlitex.Remove(staged)
	untrack := trackRepair(path)
	err = sqlitex.Copy(ctx, path, staged, copyWait)
	untrack()
	if err != nil {
		log.Warn().Err(err).Str("path", path).Msg("Session database emergency backup failed, and existing backups were preserved")
		return sessions.Snapshot{}, copyFailed(path, err)
	}
	if problem, err := quickCheck(ctx, staged); err != nil || problem != "" {
		reason := problem
		if err != nil {
			reason = cited(err)
		}
		log.Warn().Str("path", path).Str("reason", reason).Msg("Session database emergency backup failed integrity check, and existing backups were preserved")
		return sessions.Snapshot{}, &fault.StoreError{Kind: fault.ErrCorrupt, Text: fmt.Sprintf("Emergency backup of session database at %s failed its integrity check (%s), so it was deleted and earlier backups were preserved.", path, reason), Err: err}
	}
	info, err := os.Stat(staged)
	if err != nil {
		return sessions.Snapshot{}, fileFailed(path, "copied for an emergency backup because the copy could not be measured", err)
	}
	if err := fsx.Retry(func() error { return os.Rename(staged, destination) }); err != nil {
		return sessions.Snapshot{}, fileFailed(path, "copied for an emergency backup because the copy could not be renamed", err)
	}
	pruneEmergency(dir, prefix)
	return sessions.Snapshot{Path: destination, Bytes: info.Size()}, nil
}

// quickCheck runs PRAGMA quick_check on path and returns joined issues, or empty when healthy.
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

// reclaimStaging deletes leftover emergency staging copies and journals in dir older than abandonedStaging.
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

// pruneEmergency removes all but the emergencyKept newest .bak emergency copies in dir.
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
			log.Warn().Err(err).Str("copy", stale).Msg("Failed to remove stale emergency session database backup")
		}
	}
}

// VerifyFile validates a standalone database file's size, header, and integrity (falling back to schema checks above limit).
func (a admin) VerifyFile(ctx context.Context, path string, limit int64) sessions.Verified {
	return verifyFile(ctx, path, limit)
}

// verifyFile checks path with sqlitex.Check on a standalone connection so process locks are preserved. Only Good verdicts set Valid.
func verifyFile(ctx context.Context, path string, limit int64) sessions.Verified {
	if limit == 0 {
		limit = sessions.VerifyLimit
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return sessions.Verified{Message: "File not found: " + path + "."}
	}
	if err != nil {
		return sessions.Verified{Message: fmt.Sprintf("Cannot stat %s: %s.", path, cited(err))}
	}
	out := sessions.Verified{Size: info.Size(), Sized: true}
	defer trackRepair(path)()
	verdict := sqlitex.Check(ctx, path, true, true, limit)
	out.Valid, out.Message = verdict.Valid == sqlitex.Good, strs.Sentence(verdict.Message)
	return out
}

// RestoreFrom validates snapshot, ensures runtime sequence values do not regress, runs before under an exclusive lock, and restores pages in place.
func (a admin) RestoreFrom(ctx context.Context, snapshot string, before func() error) (bool, error) {
	path, err := a.file()
	if err != nil {
		return false, err
	}
	// Validate snapshot integrity before restoring any pages.
	if checked := verifyFile(ctx, snapshot, 0); !checked.Valid {
		log.Error().Str("snapshot", snapshot).Str("reason", checked.Message).Msg("Session database restore rejected invalid snapshot")
		return false, permanent(fmt.Sprintf("Snapshot %s was not restored because it failed verification: %s Nothing changed.", snapshot, strs.Sentence(checked.Message)), nil)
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

// restoreInto copies source with floored sequences over path, executing before under an exclusive lock when provided.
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
		return false, permanent(fmt.Sprintf("Snapshot %s contains zero tables, so nothing was restored.", snapshot), nil)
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
		log.Error().Err(err).Str("path", path).Msg("Failed to overwrite session database with snapshot")
		return false, restoreFailed(path, err)
	}
	sqlitex.Carry(source, path)
	return true, nil
}

// beforeFailed wraps a pre-restore callback failure into a permanent StoreError.
func beforeFailed(path string, err error) error {
	log.Error().Err(err).Str("path", path).Msg("Session database restore stopped during pre-restore hook")
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: fmt.Sprintf("Restore over session database at %s failed before modifying data: %s", path, strs.Sentence(err.Error())), Err: err}
}

// restoreFailed wraps a restore error into persistence, context, or permanent StoreError.
func restoreFailed(path string, err error) error {
	if translated := translate(path, err); errors.Is(translated, fault.ErrPersistence) {
		return translated
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: fmt.Sprintf("Failed to restore snapshot over session database at %s: %s", path, strs.Sentence(err.Error())), Err: err}
}

// floored returns snapshot if its sequence numbers meet path's high-water marks, or else a temporary copy with sequences raised.
func floored(ctx context.Context, path, snapshot string) (string, func(), error) {
	none := func() {}
	want, err := sequences(ctx, path)
	if err != nil {
		return "", none, floorRefused(path, err)
	}
	have, err := sequences(ctx, snapshot)
	if err != nil {
		return "", none, permanent(fmt.Sprintf("Could not read epoch and admission sequences from snapshot %s: %s.", snapshot, cited(err)), err)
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
		return "", none, fileFailed(path, "restored because a temporary directory could not be created beside it", err)
	}
	cleanup := func() { os.RemoveAll(work) }
	staged := filepath.Join(work, filepath.Base(path))
	if err := sqlitex.Copy(ctx, snapshot, staged, restoreWait); err != nil {
		cleanup()
		return "", none, copyFailed(snapshot, err)
	}
	// Preserve snapshot file permissions on the temporary copy.
	sqlitex.Carry(snapshot, staged)
	if err := raiseSequences(ctx, staged, raise); err != nil {
		cleanup()
		return "", none, err
	}
	return staged, cleanup, nil
}

// sequences reads AUTOINCREMENT counters for sequenced tables on a read-only connection.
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

// raiseSequences advances sqlite_sequence values in the temporary copy at path to match raise.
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
		return permanent("The snapshot has no epoch/admission sequence table, so restoring it could reuse already-issued sequence numbers. Nothing changed. Use /storage rescue to copy its sessions into a separate database.", nil)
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

// floorRefused builds a StoreError explaining why an in-place restore was refused when database epochs cannot be read.
func floorRefused(path string, err error) error {
	kind, reason := fault.ErrPermanent, ""
	if translated, ok := errors.AsType[*fault.StoreError](translate(path, err)); ok && translated.Kind != nil {
		kind, reason = translated.Kind, translated.Reason
	}
	return &fault.StoreError{Kind: kind, Text: fmt.Sprintf("Cannot read epoch numbers from %s, so an in-place restore is refused to avoid reusing epoch numbers. Use /storage rescue to copy its sessions into a new database instead.", path), Reason: reason, Err: err}
}

// EpochFloor returns the highest runtime epoch recorded in sqlite_sequence, or 0 if missing.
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

// RecoverTranscripts extracts readable transcripts from source into output using recovery.Inspect without modifying source.
func (a admin) RecoverTranscripts(ctx context.Context, source, output string, recovery sessions.Recovery) (map[string]any, error) {
	doc, _, err := a.s.rescueTranscripts(ctx, source, output, recovery)
	return doc, err
}

// LedgerRows reports whether path contains rows in admissions or worker_executions. Unreadable files log and return false.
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
		log.Debug().Err(err).Str("path", path).Msg("Failed to query runtime ledger tables, treating as empty")
		return false, nil
	}
	return rows, nil
}

// LedgerTable reports whether path has an admissions table using a read-only connection.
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

// Diagnose runs holder scans, change stamps, quick checks, journal mode checks, write probes, and structural checks across the store file.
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
		// Fall back to the probe skip reason when the copy probe fails.
		verdict = sessions.Verdict{Reason: cited(err), Unavailable: true}
	}
	out.WriteHealth, out.WriteHealthy, out.WriteUnavailable = verdict.Reason, verdict.Healthy(), verdict.Unavailable
	out.StructuralDamage = structuralDamage(ctx, path)
	return out, nil
}

// storeHolder converts a Holder to its protobuf representation.
func storeHolder(h sessions.Holder) *sessionsv1.StoreHolder {
	return &sessionsv1.StoreHolder{Pid: int32(h.PID), Target: h.Target, Unsure: h.Unsure}
}

// Deferral describes background FTS rebuild deferral tracking when concurrent holders block exclusive access.
type Deferral struct {
	Attempts        int64
	Holders         []int
	HoldersAttempts int64
	Futile          bool
}

// RebuildDeferral reads whether FTS indexes are detached and returns any active rebuild deferral record without modifying path.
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

// ReadPool summarizes reader pool usage and contention statistics for an open database file.
type ReadPool struct {
	Path                   string
	Reads, Waits, Unserved int64
	Waited, Longest        time.Duration
	InUse, Peak, Cap       int
}

// readPoolStats returns reader pool metrics keyed by resolved database path for currently open stores.
func readPoolStats() map[string]poolStats {
	budgets.Lock()
	defer budgets.Unlock()
	counts := make(map[string]poolStats, len(budgets.all))
	for key, b := range budgets.all {
		counts[key] = b.stats()
	}
	return counts
}

// ReadPools returns sorted ReadPool entries across all open database files.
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
