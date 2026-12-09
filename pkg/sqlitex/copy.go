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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What a connection of the driver does for an online backup and a restore
type backups interface {
	NewBackup(dst string) (*sqlite.Backup, error)
	NewRestore(src string) (*sqlite.Backup, error)
}

const (
	// Pages the first step of a copy in steps takes, and the fewest any later step takes
	firstStep = 256
	// Most pages one step of a copy in steps takes, so a step at a speed measured too high still ends soon
	mostStep = 1 << 14
	// Seconds one step of a copy in steps aims to take at the speed of the steps before it, so a cancelled context, or a writer waiting
	// on a rollback journal database, gets its turn within about that long
	stepSeconds = 0.1
	// Times a write of another connection may start a stepped copy of a rollback journal database over before it is taken in one go or
	// refused
	restarts = 20
	// Longest a copy of a rollback journal database may hold its read lock in one go, so no writer waits on it longer
	longestHold = 250 * time.Millisecond
	// Pause before a step SQLite found busy is tried again
	busyPause = 100 * time.Millisecond
	// Pause before a step of a rollback journal copy that SQLite found busy is tried again. A writer waiting for the copy's read lock to
	// go takes the database first, and commits within moments
	rollbackPause = 10 * time.Millisecond
	// Smallest a database SQLite wrote can be, one page of the least size
	leastPage = 512
	// How long a copy staged beside a database has to go unchanged before a later restore of that database takes it for one a stopped
	// restore left, and removes it
	abandonedStaging = 2 * time.Hour
	// How long the connection that counts the pages of a snapshot waits for another connection that holds it
	snapshotWait = 5 * time.Second
)

// URI returns the file: URI SQLite opens the database at path by, with the query after it, such as mode=ro for a read-only open. The path
// is made absolute with its links followed, and every character a URI gives a meaning of its own is escaped, so a folder whose name holds
// a ? or a # opens the database in it and not one cut short at that character. The modernc driver reads its own _pragma settings from
// the query and SQLite ignores them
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

// Whether SQLite answered that another connection holds the database
func busy(err error) bool {
	var problem *sqlite.Error
	if !errors.As(err, &problem) {
		return false
	}
	code := problem.Code() & 0xff
	return code == 5 || code == 6
}

// One connection to the database at the URI, closed with the release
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

// waitOut waits for the pause, and returns the error of a context that ends first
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

// pace is how fast the steps of one copy went: the pages they copied and the seconds they took, the time spent waiting on a busy database
// left out
type pace struct {
	pages   int
	seconds float64
}

// rate returns the pages the steps copied a second
func (p pace) rate() float64 { return float64(p.pages) / max(p.seconds, 1e-6) }

// batch returns the pages of the next step: as many as the steps before it copied in stepSeconds, from firstStep to mostStep
func (p pace) batch() int32 { return int32(min(max(firstStep, p.rate()*stepSeconds), mostStep)) }

// run steps the backup to its end, the pages of each step given by size, and checks ctx before every step, so a copy stops within one
// step of its context ending. A step SQLite finds busy is tried again after pause, until wait passed with no step getting through. When
// first is set, the first step copies one page and first runs right after it; its error ends the backup. The backup is finished
// whatever happens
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
				return fmt.Errorf("The database stayed busy for %s, so it could not be copied. Try again in a moment.", wait)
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

// Steps the backup to its end, each step of the pages given, -1 taking the rest in one step, waiting out a database another connection
// holds until wait passed without a step getting through. The context is checked before every step. The backup is finished whatever
// happens
func steps(ctx context.Context, b *sqlite.Backup, pages int32, wait time.Duration) error {
	return run(ctx, b, wait, busyPause, func(pace) int32 { return pages }, nil)
}

// stayedBusy returns the error of a copy of the database at src that waited wait for another connection holding it
func stayedBusy(src string, wait time.Duration) error {
	return fmt.Errorf("The database %s stayed busy for %s, so it could not be copied. Try again in a moment.", filepath.Base(src), wait)
}

// Copy copies the database at src into a new file at dst through SQLite, as it stands at one moment while other connections go on
// writing it. A write-ahead log database is read from one snapshot, in steps that never hold a writer up and that a write of another
// connection never starts over. A rollback journal database is read in steps that let go of its read lock between them, and is refused
// when copying it whole would hold its writers up for longer than a moment. Every step checks ctx first, so a copy stops within one step
// of its context ending. Only SQLite reads the file, so a database this process holds open keeps its locks. dst is made for its owner
// alone, refused when a file or a link is at its name, and removed when the copy fails. Wait is how long a step waits for writers
// holding the database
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
		// The read ends once the copy is through, so the log can be checkpointed past it again
		defer conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	}
	return conn.Raw(func(driverConn any) error {
		raw, ok := driverConn.(backups)
		if !ok {
			return errors.New("icebath's SQLite driver does not support online backups.")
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

// writeAhead reports whether the database at src keeps a write-ahead log, from the version byte of its header, which a read through a
// descriptor of this process takes no lock for. The byte alone decides, so a main file whose first bytes a crash damaged while its log
// still serves the pages is copied from one snapshot too. Where the header can't be read that way, the connection asks SQLite, waiting
// out a busy database until wait passed. A database SQLite can't answer for is copied the way a rollback journal database is, which
// works for both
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

// pin begins a read on the connection that lasts until the connection rolls it back, so a copy reads one snapshot of a write-ahead log
// database from its first step to its last: the writes other connections commit meanwhile neither show in the copy nor start it over,
// and a reader of the log holds no writer up. The read starts with the schema cookie in the header, which needs no readable schema, so a
// database whose schema is damaged still copies. A database another connection holds, such as one whose log index another process
// rebuilds, is waited out until wait passed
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

// Copy of a rollback journal database in steps that let go of its read lock between them, so a writer commits between two steps. A write
// of another connection between two steps starts the copy over, SQLite's own doing. After that happened more than restarts times, the
// copy is taken in one go when that holds the writers up for no longer than a moment at the speed the steps went, and refused otherwise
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
			return fmt.Errorf("The database %s keeps a rollback journal and is written all the time, so copying it whole would hold its "+
				"writers up for about %s. Try again when nothing writes it.", filepath.Base(src), hold.Round(100*time.Millisecond))
		}
		return run(ctx, b, wait, rollbackPause, func(pace) int32 { return -1 }, nil)
	}
}

// Unpublished is the error of a restore that stopped before it changed the database at Path: the step the caller gave it to run first
// failed with Err, or, with Err nil, the snapshot holds no table, which leaves no moment to run that step in before the pages land
type Unpublished struct {
	Path string
	Err  error
}

func (e *Unpublished) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("The snapshot holds no table, so it was not restored over %s. Nothing was changed.", e.Path)
	}
	return fmt.Sprintf("The restore over %s stopped before it changed anything, because the step before it failed: %s.", e.Path,
		cited(e.Err))
}

// Unwrap returns the failure of the step that runs first
func (e *Unpublished) Unwrap() error { return e.Err }

// Restore writes the database at src over the one at dst through SQLite, as RestoreWith does with no step to run first
func Restore(ctx context.Context, src, dst string, wait time.Duration) error {
	return RestoreWith(ctx, src, dst, wait, nil)
}

// RestoreWith writes the database at src over the one at dst through SQLite, page by page into the file in place, so it keeps its
// identity and the connections other processes hold on it read the new pages. src is checked first, as Check does with a limit of 2 GiB,
// because SQLite copies pages without looking at them: a snapshot that fails the check, or that can't be read at the moment, is refused
// and dst stays as it was. A dst that is not there is made from a checked copy. Where SQLite can't write the pages, such as over a file
// that holds no database, the file is replaced by a checked copy staged beside it, which is refused while another process holds it open,
// while the scan of open files can't rule one out, and while this process holds it open itself: a process left writing the replaced file
// through its open descriptor would split the database in two. A process whose open files can't be read counts when it runs this program.
// A staged copy takes the name of dst holding the lock of its first open, which every store takes to open its file, and the holders are
// looked for again under it, so no connection opens the file between that look and the swap. wait is how long the restore waits for
// connections holding dst and for that lock.
//
// before, when set, runs once right before dst first changes. Over a database in place it runs while the restore holds the write lock of
// dst and no page has landed, so no other connection can commit to it, and a copy of dst taken there holds every commit it ever
// acknowledged. A snapshot that holds no table is then refused, because it would land whole in the step before. Where a staged copy takes
// the place of dst, before runs while the copy waits for the name, and a change before made to src has the copy staged again, so the
// change lands there as it does in place. When before fails, the restore stops with an *Unpublished and changes nothing. The restored file takes the permissions of src, with its owner's own read and
// write kept. The context is checked between steps, and a restore it stops changes nothing
func RestoreWith(ctx context.Context, src, dst string, wait time.Duration, before func() error) error {
	switch checked := Check(ctx, src, true, true, stagedLimit); checked.Valid {
	case Bad:
		return fmt.Errorf("The snapshot %s did not pass its check, so nothing was restored over %s: %s", src, dst, checked.Message)
	case Unknown:
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("The snapshot %s can't be checked at the moment, so nothing was restored over %s: %s Try again in a moment.", src,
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

// pagesOf returns the pages of the database at path, read on a connection that can't write
func pagesOf(ctx context.Context, path string) (int64, error) {
	var pages int64
	err := readOnly(ctx, path, snapshotWait, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages)
	})
	return pages, err
}

// restoreHeld says what keeps a database from being replaced, from the holders Foreign found: the processes that have it open, then what
// the scan could not inspect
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
		parts = append(parts, "the processes "+strings.Join(pids, ", ")+" have it open")
	}
	if len(unsure) > 0 {
		parts = append(parts, "the scan of open files can't rule out another process, because "+strings.Join(unsure, "; "))
	}
	return strings.Join(parts, " and ")
}

// Writes the pages of src into dst in place through a connection to dst. Without before, the log of dst is folded into it first. With
// before, the first step writes one page, which takes the write lock of dst while the file is still untouched on the disk, and before
// runs there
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
		// A log left beside the file is folded into it, so the pages go over a clean file and not on top of a deep log. One that can't be
		// is written over all the same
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
			return errors.New("icebath's SQLite driver does not support restores.")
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

// Carry gives the database at dst, restored from the snapshot at src or staged from it, the permissions of the snapshot, keeping its owner's
// own read and write, without which the restored store could not be written. A failure is logged, as the pages are restored all the same
func Carry(src, dst string) {
	info, err := os.Stat(src)
	if err == nil {
		err = ChmodPinned(fsx.Resolved(dst), carried(info))
	}
	if err != nil {
		log.Warn().Err(err).Str("path", dst).Msg("The restored database could not take the permissions of its snapshot")
	}
}

// carried returns the permissions a database restored from the snapshot with the info takes: the snapshot's, with its owner's own read
// and write
func carried(info fs.FileInfo) fs.FileMode { return info.Mode().Perm() | 0o600 }

// Makes dst, which is not there, from a checked copy of src staged beside it, which takes the name holding the lock of the first open of
// dst, with before run right before. A database another opener made at the name before the copy could take it gets the pages of src in
// place instead, with before run there when it has not run yet
func place(ctx context.Context, src, dst string, wait time.Duration, before func() error) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	staged, err := stage(ctx, src, dst, wait)
	if err != nil {
		return err
	}
	// The copy staged last goes whatever happens: once it took the name, only the journals a check opened beside it are left there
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

// Replaces dst, and the journals beside it, with a checked copy of src staged beside it, after restorePages failed with failed. A dst that
// is a link keeps its place, and the file it leads to is replaced, as SQLite keeps the journals beside that file. Refused while another
// process or this one holds the file, or while the scans can't rule that out, as found before the copy is staged and again right before
// the swap, which holds the lock of the first open of dst so no store opens the file in between. before runs under that lock first
func replace(ctx context.Context, src, dst string, wait time.Duration, before func() error, failed error) error {
	target := fsx.Resolved(dst)
	if err := replaceHeld(dst, target, failed); err != nil {
		return err
	}
	staged, err := stage(ctx, src, target, wait)
	if err != nil {
		return err
	}
	// The copy staged last goes whatever happens: once it took the name, only the journals a check opened beside it are left there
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
		// The journals beside the file belong to the database it replaces: SQLite would play a log left there into the snapshot at its
		// next open, and find the database damaged or bring back rows the snapshot never held
		for _, journal := range Journals(target) {
			if err := os.Remove(journal); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return fsx.Retry(func() error { return os.Rename(staged, target) })
	})
	if err != nil {
		return err
	}
	Settle(target)
	return nil
}

// replaceHeld returns why the file at target, which dst names, can't be replaced after SQLite could not overwrite it with failed: another
// process holds it, the scans can't rule that out, or this process holds it. Nil when nothing holds it
func replaceHeld(dst, target string, failed error) error {
	if holders := Foreign(target, func(pid int) bool { return SameProgram(Argv(pid)) }); len(holders) > 0 {
		return fmt.Errorf("SQLite could not overwrite %s (%s), and the file can't be replaced while %s, so it was not changed. Close the "+
			"other programs using it, then try again.", dst, cited(failed), restoreHeld(holders))
	}
	switch held, known := heldHere(target); {
	case !known:
		return fmt.Errorf("SQLite could not overwrite %s (%s), and the file can't be replaced while the files this process has open can't "+
			"be listed, as one of them may be it, so it was not changed.", dst, cited(failed))
	case held:
		return fmt.Errorf("SQLite could not overwrite %s (%s), and the file can't be replaced while this process still has it open, so it "+
			"was not changed. Close the sessions and the features using it, then try again.", dst, cited(failed))
	}
	return nil
}

// openedMeanwhile returns the refusal of a restore whose copy could not take the name of dst, because the lock of its first open stayed
// held, by a store opening it or by a repair of it
func openedMeanwhile(dst string) error {
	return fmt.Errorf("The restore could not take the place of %s, because another opener held it the whole time, so nothing was changed. "+
		"Try again in a moment.", dst)
}

// restaged runs before while the copy of src staged beside path waits to take the place of the database dst names, and returns the copy to
// publish: staged while before left src as it was, and otherwise a fresh checked copy of src staged in its place, so what before wrote into
// src lands too. The copy returned is the one staged at that moment, also with an error, and a copy replaced by a fresh one goes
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

// stage copies src through SQLite to a new name beside the database at path, checks the copy as Check does with a limit of 2 GiB, and gives
// it the permissions of src, with its owner's own read and write. A copy SQLite reads back as anything but whole is removed and refused,
// as the copy is about to take the database's place. Copies a stopped restore left beside the database go first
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
		return "", fmt.Errorf("The copy of %s staged beside %s did not pass its check, so nothing was restored: %s", src, path,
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

// Name beside a database a copy of another is written to before it takes the database's place: a dot, the database's name, this
// process's id, the time and .restore
func staging(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"."+strconv.Itoa(os.Getpid())+"."+strconv.FormatInt(time.Now().UnixNano(), 36)+
		".restore")
}

// reclaim removes the copies restores staged beside the database at path and left there when they were stopped, with the journals
// beside them: each file that went unchanged for abandonedStaging. A copy of this process is never one of them, however old
func reclaim(path string) {
	dir, prefix := filepath.Dir(path), "."+filepath.Base(path)+"."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	horizon := time.Now().Add(-abandonedStaging)
	for _, entry := range entries {
		rest, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok {
			continue
		}
		for _, sidecar := range sidecars {
			rest = strings.TrimSuffix(rest, sidecar)
		}
		pid, _, _ := strings.Cut(rest, ".")
		if number, err := strconv.Atoi(pid); err != nil || number == os.Getpid() || !strings.HasSuffix(rest, ".restore") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && info.ModTime().Before(horizon) {
			os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// Settle flushes the folder of the database at path after a copy took its name, so the name outlives a crash. A failure is logged, as the
// database is in place all the same
func Settle(path string) {
	if err := captureSync(filepath.Dir(path)); err != nil {
		log.Warn().Err(err).Str("path", path).Msg("The folder of a database that a copy replaced could not be flushed to the disk")
	}
}

// Journals returns the paths of the write-ahead log, the shared memory and the rollback journal SQLite keeps beside the database at path,
// in that order, whether they are there or not
func Journals(path string) []string {
	out := make([]string, len(sidecars))
	for i, sidecar := range sidecars {
		out[i] = path + sidecar
	}
	return out
}

// Footprint returns the bytes the database at path takes with the journals beside it: the main file and each journal that is there. A
// write-ahead log can hold committed pages the main file lacks yet, so a copy of the database needs room for all of them. The error tells
// of a main file that is not there or a file that can't be read, and the bytes counted before it come with it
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

// Publish copies the bytes of the database at src and of each journal beside it to staging names, staging with each journal's ending,
// then moves the copies to dst and the names beside it. The journals move first and the main file last, because a copy at dst is whole
// once its main file is there and a reader counts copies by that name. When any step fails, every staged file and every file moved to dst
// is removed, so a failure leaves no copy that looks whole. Each copy is written for its owner alone, synced to the disk, and keeps the
// time its original was last changed, and the folder of dst is flushed once the copies took their names. The originals are read as bytes
// and never opened through SQLite
func Publish(src, staging, dst string) error {
	type member struct{ from, staged, to string }
	members := []member{{src, staging, dst}}
	for _, sidecar := range sidecars {
		if _, err := os.Stat(src + sidecar); err == nil {
			members = append(members, member{src + sidecar, staging + sidecar, dst + sidecar})
		}
	}
	// Only the files this publication made are removed when it fails, never a file that was at a staging name before it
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

// copyMember copies the bytes of one file to a new file at dst, made for its owner alone and synced, with the modification time of the
// original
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
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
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

// Digest returns a SHA-256 over every byte of the database at path and of each journal beside it that is there, in the order main file,
// write-ahead log, shared memory, rollback journal. Each member goes in after a label of its own with its size, so no two different sets
// of files run together into the same bytes, and a write-ahead log holding frames the main file lacks makes a different digest. Two
// databases with equal digests are the same image byte for byte. The files are read as bytes and never opened through SQLite
func Digest(path string) (string, error) {
	return digestOf(path, sidecars)
}

// sourceImage returns a SHA-256 over the bytes of the database a restore reads at path and of its write-ahead log and rollback journal that
// are there, as Digest takes them, leaving out the shared memory: a write through SQLite changes the image, and a read never does, as a
// reader writes only the shared memory. It is read while no connection of this process has the database open, so no lock of this process
// is lost to the close
func sourceImage(path string) (string, error) {
	return digestOf(path, []string{"-wal", "-journal"})
}

// digestOf returns a SHA-256 over every byte of the database at path and of each journal with one of the endings that is there, in the
// order given, each after a label of its own with its size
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

// Removes a database and the journals beside it, what is not there counting as removed
func Remove(path string) {
	for _, sidecar := range append([]string{""}, sidecars...) {
		os.Remove(path + sidecar)
	}
}

// Whether the name is that of a journal SQLite keeps beside a database, which belongs to it and to no copy of it
func Sidecar(name string) bool {
	for _, sidecar := range sidecars {
		if strings.HasSuffix(name, ".db"+sidecar) || strings.HasSuffix(name, ".sqlite"+sidecar) || strings.HasSuffix(name, ".sqlite3"+sidecar) {
			return true
		}
	}
	return false
}
