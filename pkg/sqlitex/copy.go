package sqlitex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What a connection of the driver does for an online backup and a restore
type backups interface {
	NewBackup(dst string) (*sqlite.Backup, error)
	NewRestore(src string) (*sqlite.Backup, error)
}

const (
	// Pages the first step of a copy of a rollback journal database takes
	firstStep = 256
	// Times a write of another connection may start a stepped copy over before it is taken in one go or refused
	restarts = 20
	// Longest a copy of a rollback journal database may hold its read lock in one go, so no writer waits on it longer
	longestHold = 250 * time.Millisecond
	// Pause before a step SQLite found busy is tried again
	busyPause = 100 * time.Millisecond
	// Smallest a database SQLite wrote can be, one page of the least size
	leastPage = 512
)

// Address SQLite opens the file at the path by, the query after it
func address(path, query string) (string, error) {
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

// One connection to the database at the address, closed with the release
func open(ctx context.Context, address string) (*sql.Conn, func(), error) {
	db, err := sql.Open("sqlite", address)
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

// Copies the database at src into a new file at dst through SQLite, as it stands at one moment while other connections go on writing it:
// a write-ahead log database at once, a rollback journal one in steps that let go of its read lock between them, refused when copying it
// whole would hold its writers up for longer than a moment. Only SQLite reads the file, so a database this process holds open keeps its
// locks. dst is made for its owner alone and removed when the copy fails; wait is how long a step waits for writers holding the database
func Copy(ctx context.Context, src, dst string, wait time.Duration) error {
	made, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	made.Close()
	if err := copyInto(ctx, src, dst, wait); err != nil {
		Remove(dst)
		return err
	}
	return nil
}

func copyInto(ctx context.Context, src, dst string, wait time.Duration) error {
	from, err := address(src, "mode=ro&_pragma=busy_timeout(0)")
	if err != nil {
		return err
	}
	to, err := address(dst, "_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	conn, release, err := open(ctx, from)
	if err != nil {
		return err
	}
	defer release()
	var mode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	return conn.Raw(func(driverConn any) error {
		raw, ok := driverConn.(backups)
		if !ok {
			return errors.New("The SQLite driver of icebath offers no online backups.")
		}
		b, err := raw.NewBackup(to)
		if err != nil {
			return err
		}
		if strings.EqualFold(mode, "wal") {
			return steps(ctx, b, -1, wait)
		}
		return stepped(ctx, src, b, wait)
	})
}

// Steps the backup to its end, each step of the pages given, waiting out a database another connection holds until wait passed without a
// step getting through; the backup is finished whatever happens
func steps(ctx context.Context, b *sqlite.Backup, pages int32, wait time.Duration) error {
	since := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			b.Finish()
			return err
		}
		more, err := b.Step(pages)
		switch {
		case busy(err):
			if time.Since(since) > wait {
				b.Finish()
				return fmt.Errorf("The database stayed busy for %s, so it could not be copied. Try again in a moment.", wait)
			}
			time.Sleep(busyPause)
			continue
		case err != nil:
			b.Finish()
			return err
		case !more:
			return b.Finish()
		}
		since = time.Now()
	}
}

// Copy of a rollback journal database in steps that let go of its read lock between them. A write of another connection between two steps
// starts the copy over, SQLite's own doing; after that happened too often, the copy is taken in one go when that holds the writers up for
// no longer than a moment at the speed the steps went, and refused otherwise
func stepped(ctx context.Context, src string, b *sqlite.Backup, wait time.Duration) error {
	pages, started := firstStep, 0
	last, copied := -1, 0
	var spent time.Duration
	since := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			b.Finish()
			return err
		}
		began := time.Now()
		more, err := b.Step(int32(pages))
		took := time.Since(began)
		switch {
		case busy(err):
			if time.Since(since) > wait {
				b.Finish()
				return fmt.Errorf("The database %s stayed busy for %s, so it could not be copied. Try again in a moment.", filepath.Base(src), wait)
			}
			time.Sleep(busyPause)
			continue
		case err != nil:
			b.Finish()
			return err
		case !more:
			return b.Finish()
		}
		since = time.Now()
		remaining, total := b.Remaining(), b.PageCount()
		spent += took
		if last >= 0 && remaining >= last {
			started++
			copied += total - remaining
		} else if last >= 0 {
			copied += last - remaining
		} else {
			copied += total - remaining
		}
		last = remaining
		rate := float64(copied) / max(spent.Seconds(), 1e-6)
		pages = max(firstStep, int(rate/10))
		if started < restarts {
			continue
		}
		hold := time.Duration(float64(total) / max(rate, 1) * float64(time.Second))
		if hold > longestHold {
			b.Finish()
			return fmt.Errorf("The database %s keeps a rollback journal and is written all the time, so copying it whole would hold its "+
				"writers up for about %s. Try again when nothing writes it.", filepath.Base(src), hold.Round(100*time.Millisecond))
		}
		return steps(ctx, b, -1, wait)
	}
}

// Why the database at the path can't be used, nil when SQLite finds it whole: a file that holds nothing or no database, or what PRAGMA
// integrity_check finds in it; PRAGMA quick_check, which leaves out the indexes, for a file larger than limit when limit is above zero.
// Only SQLite reads the file, so a database this process holds open keeps its locks
func Verify(ctx context.Context, path string, limit int64) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	switch {
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s is no file.", path)
	case info.Size() == 0:
		return fmt.Errorf("%s holds nothing.", path)
	case info.Size() < leastPage:
		return fmt.Errorf("%s holds %d bytes, too few for a database.", path, info.Size())
	}
	from, err := address(path, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	conn, release, err := open(ctx, from)
	if err != nil {
		return err
	}
	defer release()
	check := "PRAGMA integrity_check"
	if limit > 0 && info.Size() > limit {
		check = "PRAGMA quick_check"
	}
	rows, err := conn.QueryContext(ctx, check)
	if err != nil {
		return fmt.Errorf("SQLite can't read %s: %s.", path, strings.TrimSuffix(err.Error(), "."))
	}
	defer rows.Close()
	var found []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		found = append(found, line)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("SQLite can't read %s: %s.", path, strings.TrimSuffix(err.Error(), "."))
	}
	if len(found) == 1 && found[0] == "ok" {
		return nil
	}
	if len(found) > 5 {
		found = append(found[:5], strconv.Itoa(len(found)-5)+" more")
	}
	return fmt.Errorf("%s is damaged: %s.", path, strings.Join(found, "; "))
}

// Writes the database at src over the one at dst through SQLite, page by page into the file in place, so it keeps its identity and the
// connections other processes hold on it read the new pages; a dst that is not there is made from a copy. Where SQLite can't write the
// pages, such as over a file that holds no database, the file is replaced, which is refused while another process holds it open. wait is
// how long the restore waits for connections holding dst
func Restore(ctx context.Context, src, dst string, wait time.Duration) error {
	if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
		return place(ctx, src, dst, wait)
	}
	err := restorePages(ctx, src, dst, wait)
	if err == nil || ctx.Err() != nil || busy(err) {
		return err
	}
	if holders := Holders(dst); len(holders) > 0 {
		pids := make([]string, len(holders))
		for i, pid := range holders {
			pids[i] = strconv.Itoa(pid)
		}
		return fmt.Errorf("SQLite could not write over %s (%s), and the processes %s hold it open, so it was left as it was. Close them and "+
			"try again.", dst, strings.TrimSuffix(err.Error(), "."), strings.Join(pids, ", "))
	}
	return replace(ctx, src, dst, wait)
}

// Writes the pages of src into dst in place through a connection to dst, its log folded into it first
func restorePages(ctx context.Context, src, dst string, wait time.Duration) error {
	to, err := address(dst, "_pragma=busy_timeout("+strconv.FormatInt(wait.Milliseconds(), 10)+")")
	if err != nil {
		return err
	}
	from, err := address(src, "mode=ro")
	if err != nil {
		return err
	}
	conn, release, err := open(ctx, to)
	if err != nil {
		return err
	}
	defer release()
	// A log left beside the file is folded into it, so the pages written are the whole of what readers read; one that can't be is told by
	// the restore itself
	conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	return conn.Raw(func(driverConn any) error {
		raw, ok := driverConn.(backups)
		if !ok {
			return errors.New("The SQLite driver of icebath offers no restores.")
		}
		b, err := raw.NewRestore(from)
		if err != nil {
			return err
		}
		return steps(ctx, b, -1, wait)
	})
}

// Makes dst from a copy of src written beside it and moved into place
func place(ctx context.Context, src, dst string, wait time.Duration) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	staged := staging(dst)
	if err := Copy(ctx, src, staged, wait); err != nil {
		return err
	}
	if err := fsx.Retry(func() error { return os.Rename(staged, dst) }); err != nil {
		Remove(staged)
		return err
	}
	return nil
}

// Replaces dst, and the journals beside it, with a copy of src written beside it
func replace(ctx context.Context, src, dst string, wait time.Duration) error {
	staged := staging(dst)
	if err := Copy(ctx, src, staged, wait); err != nil {
		return err
	}
	for _, sidecar := range sidecars {
		if err := os.Remove(dst + sidecar); err != nil && !errors.Is(err, fs.ErrNotExist) {
			Remove(staged)
			return err
		}
	}
	if err := fsx.Retry(func() error { return os.Rename(staged, dst) }); err != nil {
		Remove(staged)
		return err
	}
	return nil
}

// Name beside a database a copy of another is written to before it takes the database's place
func staging(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"."+strconv.Itoa(os.Getpid())+"."+strconv.FormatInt(time.Now().UnixNano(), 36)+
		".restore")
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
