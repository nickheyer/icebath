package sqlitex

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"modernc.org/sqlite"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// backups is implemented by SQLite driver connections that support online backup and restore.
type backups interface {
	NewBackup(dst string) (*sqlite.Backup, error)
	NewRestore(src string) (*sqlite.Backup, error)
}

const (
	// firstStep is the page count for the initial backup step and the minimum for subsequent steps.
	firstStep = 256
	// mostStep caps the page count per backup step.
	mostStep = 1 << 14
	// stepSeconds is the target duration per backup step for adaptive pacing.
	stepSeconds = 0.1
	// restarts is the maximum number of rollback-journal backup restarts before deciding whether to copy in a single locked pass.
	restarts = 20
	// longestHold is the maximum estimated read-lock duration allowed for a single-step rollback-journal copy.
	longestHold = 250 * time.Millisecond
	// busyPause is the retry delay when SQLite reports the database is busy.
	busyPause = 100 * time.Millisecond
	// rollbackPause is the short retry delay for a busy rollback-journal copy so waiting writers commit quickly.
	rollbackPause = 10 * time.Millisecond
	// leastPage is the minimum valid SQLite database size (one 512-byte page).
	leastPage = 512
	// abandonedStaging is the age after which leftover restore staging files from other processes are removed.
	abandonedStaging = 2 * time.Hour
	// snapshotWait is the busy timeout when counting pages in a snapshot.
	snapshotWait = 5 * time.Second
)

// URI builds a file: URI for path with query appended (such as mode=ro).
// It resolves symlinks and escapes URI-reserved characters (such as '?' and '#').
func URI(path, query string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	slashed := filepath.ToSlash(fsx.Resolved(abs))
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return (&url.URL{Scheme: "file", Path: slashed}).String() + "?" + query, nil
}

// busy reports whether SQLite returned SQLITE_BUSY or SQLITE_LOCKED.
func busy(err error) bool {
	var problem *sqlite.Error
	if !errors.As(err, &problem) {
		return false
	}
	code := problem.Code() & 0xff
	return code == 5 || code == 6
}

// open opens a single-connection SQLite pool for uri and returns the connection with a cleanup function.
func open(ctx context.Context, uri string) (*sql.Conn, func(), error) {
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return conn, func() {
		conn.Close()
		db.Close()
	}, nil
}

// waitOut sleeps for pause or returns early if ctx is canceled.
func waitOut(ctx context.Context, pause time.Duration) error {
	timer := time.NewTimer(pause)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// pace tracks pages copied and active copy duration (excluding busy waits).
type pace struct {
	pages   int
	seconds float64
}

// rate returns the copy speed in pages per second.
func (p pace) rate() float64 { return float64(p.pages) / max(p.seconds, 1e-6) }

// batch returns the page count for the next step, clamped to [firstStep, mostStep].
func (p pace) batch() int32 { return int32(min(max(firstStep, p.rate()*stepSeconds), mostStep)) }

// run drives b to completion using page counts from size, retrying busy errors after pause up to wait.
// If first is non-nil, the initial step copies one page and runs first before continuing. Always finishes b.
func run(ctx context.Context, b *sqlite.Backup, wait, pause time.Duration, size func(pace) int32, first func() error) error {
	var p pace
	last := -1
	since := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			b.Finish()
			return err
		}
		pages := size(p)
		if first != nil {
			pages = 1
		}
		began := time.Now()
		more, err := b.Step(pages)
		took := time.Since(began)
		switch {
		case busy(err):
			if time.Since(since) > wait {
				b.Finish()
				return fmt.Errorf("The database stayed busy for %s, so it could not be copied. Try again shortly.", wait)
			}
			if err := waitOut(ctx, pause); err != nil {
				b.Finish()
				return err
			}
			continue
		case err != nil:
			b.Finish()
			return err
		case !more:
			return b.Finish()
		}
		since = time.Now()
		remaining := b.Remaining()
		if last < 0 || remaining >= last {
			p.pages += b.PageCount() - remaining
		} else {
			p.pages += last - remaining
		}
		last = remaining
		p.seconds += took.Seconds()
		if first != nil {
			ran := first
			first = nil
			if err := ran(); err != nil {
				b.Finish()
				return err
			}
		}
	}
}

// steps runs b with a fixed page count per step (-1 copies all remaining pages) and finishes b on return.
func steps(ctx context.Context, b *sqlite.Backup, pages int32, wait time.Duration) error {
	return run(ctx, b, wait, busyPause, func(pace) int32 { return pages }, nil)
}

// stayedBusy formats an error when copying src timed out waiting for locks.
func stayedBusy(src string, wait time.Duration) error {
	return fmt.Errorf("Database %s stayed busy for %s, so it could not be copied. Try again shortly.", filepath.Base(src), wait)
}

// Copy copies the database at src to a new private file at dst using SQLite online backup.
// WAL databases are read from a single consistent snapshot. Rollback-journal databases yield between steps unless continuous writes force a bounded single-lock pass.
// dst must not already exist (including as a symlink) and is removed if Copy fails.
func Copy(ctx context.Context, src, dst string, wait time.Duration) error {
	if err := create(dst); err != nil {
		return err
	}
	if err := copyInto(ctx, src, dst, wait); err != nil {
		Remove(dst)
		return err
	}
	return nil
}

func copyInto(ctx context.Context, src, dst string, wait time.Duration) error {
	from, err := URI(src, "mode=ro&_pragma=busy_timeout(0)")
	if err != nil {
		return err
	}
	to, err := URI(dst, "_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	conn, release, err := open(ctx, from)
	if err != nil {
		return err
	}
	defer release()
	logged, err := writeAhead(ctx, conn, src, wait)
	if err != nil {
		return err
	}
	if logged {
		if err := pin(ctx, conn, src, wait); err != nil {
			return err
		}
		// Release the read transaction so WAL checkpoints can advance after the backup.
		defer conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	}
	return conn.Raw(func(driverConn any) error {
		raw, ok := driverConn.(backups)
		if !ok {
			return errors.New("SQLite driver does not support online backups.")
		}
		b, err := raw.NewBackup(to)
		if err != nil {
			return err
		}
		if logged {
			return run(ctx, b, wait, busyPause, pace.batch, nil)
		}
		return stepped(ctx, src, b, wait)
	})
}

// writeAhead reports whether src uses WAL mode by inspecting header byte 18 without taking locks, falling back to PRAGMA journal_mode.
func writeAhead(ctx context.Context, conn *sql.Conn, src string, wait time.Duration) (bool, error) {
	if head, ok := headerOf(src, 19); ok {
		return len(head) == 19 && head[18] == 2, nil
	}
	since := time.Now()
	for {
		var mode string
		err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode)
		switch {
		case err == nil:
			return strings.EqualFold(mode, "wal"), nil
		case ctx.Err() != nil:
			return false, ctx.Err()
		case !busy(err):
			return false, nil
		case time.Since(since) > wait:
			return false, stayedBusy(src, wait)
		}
		if err := waitOut(ctx, busyPause); err != nil {
			return false, err
		}
	}
}

// pin starts a read transaction on conn by querying PRAGMA schema_version so WAL backups read a consistent snapshot.
func pin(ctx context.Context, conn *sql.Conn, src string, wait time.Duration) error {
	since := time.Now()
	for {
		_, err := conn.ExecContext(ctx, "BEGIN")
		if err == nil {
			var version int64
			if err = conn.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version); err == nil {
				return nil
			}
			conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case !busy(err):
			return err
		case time.Since(since) > wait:
			return stayedBusy(src, wait)
		}
		if err := waitOut(ctx, busyPause); err != nil {
			return err
		}
	}
}

// stepped backs up a rollback-journal database incrementally, releasing the read lock between steps.
// After restarts concurrent writes reset the backup, it finishes in one step if estimated hold time <= longestHold, or returns an error.
func stepped(ctx context.Context, src string, b *sqlite.Backup, wait time.Duration) error {
	var p pace
	started, last := 0, -1
	since := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			b.Finish()
			return err
		}
		began := time.Now()
		more, err := b.Step(p.batch())
		took := time.Since(began)
		switch {
		case busy(err):
			if time.Since(since) > wait {
				b.Finish()
				return stayedBusy(src, wait)
			}
			if err := waitOut(ctx, rollbackPause); err != nil {
				b.Finish()
				return err
			}
			continue
		case err != nil:
			b.Finish()
			return err
		case !more:
			return b.Finish()
		}
		since = time.Now()
		remaining, total := b.Remaining(), b.PageCount()
		p.seconds += took.Seconds()
		switch {
		case last < 0:
			p.pages += total - remaining
		case remaining >= last:
			started++
			p.pages += total - remaining
		default:
			p.pages += last - remaining
		}
		last = remaining
		if started <= restarts {
			continue
		}
		hold := time.Duration(float64(total) / max(p.rate(), 1) * float64(time.Second))
		if hold > longestHold {
			b.Finish()
			return fmt.Errorf("Database %s uses a rollback journal and is under continuous writes, so copying it in one pass would block writers "+
				"for about %s. Retry when idle.", filepath.Base(src), hold.Round(100*time.Millisecond))
		}
		return run(ctx, b, wait, rollbackPause, func(pace) int32 { return -1 }, nil)
	}
}

// Unpublished indicates RestoreWith stopped before modifying Path, either because the pre-restore hook returned Err or because the snapshot contains no tables (Err == nil).
type Unpublished struct {
	Path string
	Err  error
}

func (e *Unpublished) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("Snapshot contains no tables, so it was not restored over %s. No changes were made.", e.Path)
	}
	return fmt.Sprintf("Restore over %s stopped before making changes because the pre-restore hook failed: %s.", e.Path,
		cited(e.Err))
}

// Unwrap returns the pre-restore hook error.
func (e *Unpublished) Unwrap() error { return e.Err }

// Restore overwrites dst with src via SQLite without a pre-restore hook.
func Restore(ctx context.Context, src, dst string, wait time.Duration) error {
	return RestoreWith(ctx, src, dst, wait, nil)
}

// RestoreWith restores src over dst after verifying src (up to 2 GiB integrity check).
// It writes pages in place when dst is an existing database, or stages a checked copy for atomic replacement when dst is missing or non-SQLite (refusing if open in another or current process).
// If before is non-nil, it runs once under the write lock before dst changes. Snapshots with no tables are rejected, and any hook failure returns *Unpublished.
func RestoreWith(ctx context.Context, src, dst string, wait time.Duration, before func() error) error {
	switch checked := Check(ctx, src, true, true, stagedLimit); checked.Valid {
	case Bad:
		return fmt.Errorf("Snapshot %s failed verification, so nothing was restored over %s: %s", src, dst, checked.Message)
	case Unknown:
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("Cannot verify snapshot %s right now, so nothing was restored over %s: %s Try again shortly.", src,
			dst, checked.Message)
	}
	if before != nil {
		pages, err := pagesOf(ctx, src)
		if err != nil {
			return err
		}
		if pages < 2 {
			return &Unpublished{Path: dst}
		}
	}
	if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
		return place(ctx, src, dst, wait, before)
	}
	err := restorePages(ctx, src, dst, wait, before)
	var unpublished *Unpublished
	if err == nil || ctx.Err() != nil || busy(err) || errors.As(err, &unpublished) {
		return err
	}
	return replace(ctx, src, dst, wait, before, err)
}

// pagesOf returns the page count of path using a read-only connection.
func pagesOf(ctx context.Context, path string) (int64, error) {
	var pages int64
	err := readOnly(ctx, path, snapshotWait, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages)
	})
	return pages, err
}

// restoreHeld formats Holder entries blocking replacement into a human-readable clause.
func restoreHeld(holders []Holder) string {
	var pids, unsure []string
	for _, holder := range holders {
		switch pid := strconv.Itoa(holder.PID); {
		case holder.Unsure:
			if !slices.Contains(unsure, holder.Target) {
				unsure = append(unsure, holder.Target)
			}
		case !slices.Contains(pids, pid):
			pids = append(pids, pid)
		}
	}
	var parts []string
	if len(pids) > 0 {
		parts = append(parts, "PIDs "+strings.Join(pids, ", ")+" have it open")
	}
	if len(unsure) > 0 {
		parts = append(parts, "the open-file scan cannot rule out another process ("+strings.Join(unsure, "; ")+")")
	}
	return strings.Join(parts, " and ")
}

// restorePages writes pages from src into dst in place.
// Without before, it truncates any existing WAL first. With before, the hook runs after writing the first page under the write lock.
func restorePages(ctx context.Context, src, dst string, wait time.Duration, before func() error) error {
	to, err := URI(dst, "_pragma=busy_timeout("+strconv.FormatInt(wait.Milliseconds(), 10)+")")
	if err != nil {
		return err
	}
	from, err := URI(src, "mode=ro")
	if err != nil {
		return err
	}
	conn, release, err := open(ctx, to)
	if err != nil {
		return err
	}
	defer release()
	var first func() error
	if before == nil {
		// Fold any existing WAL into the main file before overwriting pages.
		conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	} else {
		first = func() error {
			if err := before(); err != nil {
				return &Unpublished{Path: dst, Err: err}
			}
			return nil
		}
	}
	err = conn.Raw(func(driverConn any) error {
		raw, ok := driverConn.(backups)
		if !ok {
			return errors.New("SQLite driver does not support online restores.")
		}
		b, err := raw.NewRestore(from)
		if err != nil {
			return err
		}
		return run(ctx, b, wait, busyPause, pace.batch, first)
	})
	if err == nil {
		Carry(src, dst)
	}
	return err
}

// Carry copies src's permission bits to dst (preserving owner read/write) and logs a warning on failure.
func Carry(src, dst string) {
	info, err := os.Stat(src)
	if err == nil {
		err = ChmodPinned(fsx.Resolved(dst), carried(info))
	}
	if err != nil {
		log.Warn().Err(err).Str("path", dst).Msg("Failed to apply snapshot permissions to restored database")
	}
}

// carried returns info.Mode().Perm() with owner read and write bits set.
func carried(info fs.FileInfo) fs.FileMode { return info.Mode().Perm() | 0o600 }

// place creates a missing dst from a verified staged copy of src under the FirstOpen lock, or falls back to restorePages if dst appears concurrently.
func place(ctx context.Context, src, dst string, wait time.Duration, before func() error) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	staged, err := stage(ctx, src, dst, wait)
	if err != nil {
		return err
	}
	// Remove staged (or leftover sidecars after rename) on all return paths.
	defer func() { Remove(staged) }()
	made, pending := false, before
	err = FirstOpen(dst, wait, func(locked bool) error {
		if !locked {
			return openedMeanwhile(dst)
		}
		if made = fsx.Lexists(dst); made {
			return nil
		}
		pending = nil
		fresh, err := restaged(ctx, src, dst, dst, staged, wait, before)
		staged = fresh
		if err != nil {
			return err
		}
		if made = fsx.Lexists(dst); made {
			return nil
		}
		return fsx.Retry(func() error { return os.Rename(staged, dst) })
	})
	switch {
	case err != nil:
		return err
	case made:
		return restorePages(ctx, src, dst, wait, pending)
	}
	Settle(dst)
	return nil
}

// replace swaps a non-SQLite dst (resolved past symlinks) with a verified staged copy under the FirstOpen lock after checking no process has it open.
func replace(ctx context.Context, src, dst string, wait time.Duration, before func() error, failed error) error {
	target := fsx.Resolved(dst)
	if err := replaceHeld(dst, target, failed); err != nil {
		return err
	}
	staged, err := stage(ctx, src, target, wait)
	if err != nil {
		return err
	}
	// Remove staged (or leftover sidecars after rename) on all return paths.
	defer func() { Remove(staged) }()
	err = FirstOpen(dst, wait, func(locked bool) error {
		if !locked {
			return openedMeanwhile(dst)
		}
		fresh, err := restaged(ctx, src, dst, target, staged, wait, before)
		staged = fresh
		if err != nil {
			return err
		}
		if err := replaceHeld(dst, target, failed); err != nil {
			return err
		}
		return swapTarget(staged, target)
	})
	if err != nil {
		return err
	}
	Settle(target)
	return nil
}

// swapTarget moves existing journal sidecars aside before renaming staged over target, restoring the sidecars if the rename fails and
// deleting them only after the replacement succeeds.
func swapTarget(staged, target string) error {
	return swapTargetWith(staged, target, func(from, to string) error {
		return fsx.Retry(func() error { return os.Rename(from, to) })
	})
}

// swapTargetWith implements swapTarget using rename for journal moves, staged replacement, and rollback.
func swapTargetWith(staged, target string, rename func(from, to string) error) error {
	type movedJournal struct{ original, aside string }
	var moved []movedJournal
	restore := func(cause error) error {
		var failed []string
		var errs []error
		for i := len(moved) - 1; i >= 0; i-- {
			if err := rename(moved[i].aside, moved[i].original); err != nil {
				failed = append(failed, moved[i].aside)
				errs = append(errs, err)
			}
		}
		if len(errs) == 0 {
			return cause
		}
		joined := errors.Join(errs...)
		if len(failed) == 1 {
			return fmt.Errorf("Could not replace %s (%w), and could not restore moved journal %s (%w). Rename the journal back before opening the database.",
				target, cause, failed[0], joined)
		}
		return fmt.Errorf("Could not replace %s (%w), and could not restore moved journals %s (%w). Rename each journal back before opening the database.",
			target, cause, strings.Join(failed, ", "), joined)
	}
	stamp := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	for _, journal := range Journals(target) {
		aside := fmt.Sprintf("%s.replacing-%s", journal, stamp)
		if err := rename(journal, aside); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return restore(err)
		}
		moved = append(moved, movedJournal{original: journal, aside: aside})
	}
	if err := rename(staged, target); err != nil {
		return restore(err)
	}
	for _, m := range moved {
		if err := os.Remove(m.aside); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Err(err).Str("path", m.aside).Msg("Failed to remove replaced journal file")
		}
	}
	return nil
}

// replaceHeld returns an error if target is open in another process, in this process, or if open files cannot be inspected.
func replaceHeld(dst, target string, failed error) error {
	if holders := Foreign(target, func(pid int) bool { return SameProgram(Argv(pid)) }); len(holders) > 0 {
		return fmt.Errorf("SQLite could not overwrite %s (%s), and the file cannot be replaced while %s. No changes were made. Close the "+
			"other programs using it and retry.", dst, cited(failed), restoreHeld(holders))
	}
	switch held, known := heldHere(target); {
	case !known:
		return fmt.Errorf("SQLite could not overwrite %s (%s), and the file cannot be replaced because open files in this process cannot "+
			"be enumerated. No changes were made.", dst, cited(failed))
	case held:
		return fmt.Errorf("SQLite could not overwrite %s (%s), and the file cannot be replaced while open in this process. No changes were "+
			"made. Close active sessions and features using it, then retry.", dst, cited(failed))
	}
	return nil
}

// openedMeanwhile formats the error when another opener retained the FirstOpen lock for dst across the entire wait.
func openedMeanwhile(dst string) error {
	return fmt.Errorf("Could not replace %s because another opener retained the lock for the entire wait. No changes were made. "+
		"Try again shortly.", dst)
}

// restaged runs before and re-stages src if before modified src, returning the active staged path even on error.
func restaged(ctx context.Context, src, dst, path, staged string, wait time.Duration, before func() error) (string, error) {
	if before == nil {
		return staged, nil
	}
	was, err := sourceImage(src)
	if err != nil {
		return staged, err
	}
	if err := before(); err != nil {
		return staged, &Unpublished{Path: dst, Err: err}
	}
	now, err := sourceImage(src)
	if err != nil || now == was {
		return staged, err
	}
	fresh, err := stage(ctx, src, path, wait)
	if err != nil {
		return staged, err
	}
	Remove(staged)
	return fresh, nil
}

// stage copies src to a temporary file beside path, verifies it up to stagedLimit, and applies src's permissions.
func stage(ctx context.Context, src, path string, wait time.Duration) (string, error) {
	reclaim(path)
	staged := staging(path)
	if err := Copy(ctx, src, staged, wait); err != nil {
		return "", err
	}
	if checked := Check(ctx, staged, true, true, stagedLimit); checked.Valid != Good {
		Remove(staged)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return "", fmt.Errorf("Staged copy of %s beside %s failed verification. No changes were made: %s", src, path,
			checked.Message)
	}
	if info, err := os.Stat(src); err == nil {
		if err := ChmodPinned(staged, carried(info)); err != nil {
			Remove(staged)
			return "", err
		}
	}
	return staged, nil
}

// staging returns a unique temporary filename beside path for staging a restore.
func staging(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"."+strconv.Itoa(os.Getpid())+"."+strconv.FormatInt(time.Now().UnixNano(), 36)+
		".restore")
}

// reclaim removes stale restore staging files, their sidecars, and leftover .replacing- journals
// created by other PIDs and unmodified for abandonedStaging.
func reclaim(path string) {
	dir, base := filepath.Dir(path), filepath.Base(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	horizon := time.Now().Add(-abandonedStaging)
	for _, entry := range entries {
		pid, ok := reclaimablePID(entry.Name(), base)
		if !ok || pid == os.Getpid() {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && info.ModTime().Before(horizon) {
			os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// reclaimablePID extracts the owning PID from a restore staging filename (.<base>.<pid>.<stamp>.restore[sidecar])
// or a moved journal aside filename (<base><sidecar>.replacing-<pid>-<nanos>).
func reclaimablePID(name, base string) (int, bool) {
	if rest, ok := strings.CutPrefix(name, "."+base+"."); ok {
		for _, sidecar := range sidecars {
			rest = strings.TrimSuffix(rest, sidecar)
		}
		pid, _, _ := strings.Cut(rest, ".")
		if number, err := strconv.Atoi(pid); err == nil && strings.HasSuffix(rest, ".restore") {
			return number, true
		}
		return 0, false
	}
	for _, sidecar := range sidecars {
		rest, ok := strings.CutPrefix(name, base+sidecar+".replacing-")
		if !ok {
			continue
		}
		pid, nanos, ok := strings.Cut(rest, "-")
		if !ok {
			return 0, false
		}
		number, err := strconv.Atoi(pid)
		if err != nil || number <= 0 {
			return 0, false
		}
		if _, err := strconv.ParseInt(nanos, 10, 64); err != nil {
			return 0, false
		}
		return number, true
	}
	return 0, false
}

// Settle fsyncs the parent directory of path after replacing a database and logs a warning on failure.
func Settle(path string) {
	if err := captureSync(filepath.Dir(path)); err != nil {
		log.Warn().Err(err).Str("path", path).Msg("Failed to sync parent directory after replacing database")
	}
}

// Journals returns the WAL, SHM, and rollback journal paths for path in that order.
func Journals(path string) []string {
	out := make([]string, len(sidecars))
	for i, sidecar := range sidecars {
		out[i] = path + sidecar
	}
	return out
}

// Footprint returns the combined byte size of path and any existing journal sidecars.
func Footprint(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	total := info.Size()
	for _, journal := range Journals(path) {
		info, err := os.Stat(journal)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return total, err
		}
		total += info.Size()
	}
	return total, nil
}

// Publish copies src and its sidecars to staging paths with 0600 permissions, fsyncs them, preserves modtimes,
// and renames sidecars first and the main file last to dst, rolling back newly created files on error.
func Publish(src, staging, dst string) error {
	type member struct{ from, staged, to string }
	members := []member{{src, staging, dst}}
	for _, sidecar := range sidecars {
		if _, err := os.Stat(src + sidecar); err == nil {
			members = append(members, member{src + sidecar, staging + sidecar, dst + sidecar})
		}
	}
	// Remove only files created by this call on failure, preserving pre-existing staging files.
	var made, published []string
	undo := func() {
		for _, name := range append(made, published...) {
			os.Remove(name)
		}
	}
	for _, m := range members {
		if err := copyMember(m.from, m.staged); err != nil {
			undo()
			return err
		}
		made = append(made, m.staged)
	}
	for _, m := range append(slices.Clone(members[1:]), members[0]) {
		if err := fsx.Retry(func() error { return os.Rename(m.staged, m.to) }); err != nil {
			undo()
			return err
		}
		published = append(published, m.to)
	}
	Settle(dst)
	return nil
}

// copyMember copies src to a new private (0600) file at dst, fsyncs it, and preserves the source modification time.
func copyMember(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := openNew(dst)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if closed := out.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Chtimes(dst, time.Now(), info.ModTime())
	}
	if err != nil {
		os.Remove(dst)
	}
	return err
}

// Digest computes a SHA-256 hash over the main database file at path and its sidecars (WAL, SHM, journal) using raw file reads.
func Digest(path string) (string, error) {
	return digestOf(path, sidecars)
}

// sourceImage hashes the main database file, WAL, and rollback journal (omitting SHM, which readers can modify) while no connection is open.
func sourceImage(path string) (string, error) {
	return digestOf(path, []string{"-wal", "-journal"})
}

// digestOf hashes path and any existing sidecars in endings, framing each file with its label and byte size.
func digestOf(path string, endings []string) (string, error) {
	hash := sha256.New()
	members := [][2]string{{"main", path}}
	for _, sidecar := range endings {
		if _, err := os.Stat(path + sidecar); err == nil {
			members = append(members, [2]string{sidecar, path + sidecar})
		}
	}
	for _, m := range members {
		f, err := os.Open(m[1])
		if err != nil {
			return "", err
		}
		info, err := f.Stat()
		if err == nil {
			fmt.Fprintf(hash, "\x00%s:%d\x00", m[0], info.Size())
			_, err = io.Copy(hash, f)
		}
		f.Close()
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// Remove deletes path and its SQLite sidecar files, ignoring missing files.
func Remove(path string) {
	for _, sidecar := range append([]string{""}, sidecars...) {
		os.Remove(path + sidecar)
	}
}

// Sidecar reports whether name has a SQLite journal suffix (.db-wal, .sqlite-shm, etc.).
func Sidecar(name string) bool {
	for _, sidecar := range sidecars {
		if strings.HasSuffix(name, ".db"+sidecar) || strings.HasSuffix(name, ".sqlite"+sidecar) || strings.HasSuffix(name, ".sqlite3"+sidecar) {
			return true
		}
	}
	return false
}
