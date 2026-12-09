package sqlitex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const (
	// stagedLimit is the size above which the check of a snapshot a restore writes, and of the copy it stages, reads the header and the
	// schema in place of the full integrity check, which walks every page and takes minutes on a file of many gigabytes
	stagedLimit int64 = 2 << 30
	// integrityShown is how many findings of a failed integrity check a verdict quotes
	integrityShown = 5
	// checkWait is how long a connection of a check waits for another connection that holds the database, after which the check says it
	// could not read the file at the moment
	checkWait = time.Second
)

// Tri is what a check of a database file found
type Tri int

const (
	// Unknown is a file SQLite could not read at the moment, because another connection holds or locks it or it can't be opened, which
	// says nothing of its bytes. Nothing is restored over or from such a file
	Unknown Tri = iota
	// Good is a file whose checks all passed
	Good
	// Bad is a file whose bytes are wrong: not there, too small, not a database, or damaged where SQLite reads it
	Bad
)

// Verdict is the finding of a check of a database file
type Verdict struct {
	Valid Tri
	// Message says what the check found, in whole sentences
	Message string
	// Size is the size of the main file in bytes, known when Sized
	Size  int64
	Sized bool
}

// Check judges the database file at path: whether it is there and large enough, whether it starts with the SQLite header when header is
// set, and then, when pragma is set, PRAGMA integrity_check on a connection that can't write. A file larger than a positive limit gets a
// probe that reads only the header cookie and the schema, as the integrity check walks every page. The verdict is Good when every check
// passed, Bad when the bytes are wrong, and Unknown when SQLite could not read the file at the moment: a connection that holds it, a file
// that can't be opened, a context that ended. Only SQLITE_NOTADB and SQLITE_CORRUPT from SQLite accuse the bytes.
//
// A main file cut short, or one whose header is damaged, is not judged by its bytes alone while a write-ahead log of it is there to be
// read, because a writer that crashed can leave every committed page in the log, the first included: SQLite then counts the pages it can
// read through the log, a log that holds none leaves the file Bad, and the checks run through the log, the size of what they read being
// the larger of the main file and the pages. An empty main file is judged by its bytes, since SQLite throws the log of an empty main
// file away at its first open. The header is read without opening SQLite and without releasing a lock this process holds on the file,
// and a header that can't be read that way leaves the verdict to SQLite. Only SQLite opens the file, so a database this process has
// open keeps its locks
func Check(ctx context.Context, path string, header, pragma bool, limit int64) Verdict {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Verdict{Valid: Bad, Message: fmt.Sprintf("There is no file at %s.", path)}
	case err != nil:
		return Verdict{Valid: Bad, Message: fmt.Sprintf("%s can't be measured: %s.", path, cited(err))}
	}
	out := Verdict{Size: info.Size(), Sized: true}
	if !info.Mode().IsRegular() {
		out.Valid, out.Message = Bad, fmt.Sprintf("%s is not a file.", path)
		return out
	}
	size := info.Size()
	served := pragma && size > 0 && walServes(path)
	// raw is what the main file's bytes say of it alone, and note what a verdict SQLite reaches through the log starts with
	var raw, note string
	if header && size >= HeaderSize {
		head, ok := headerOf(path, len(headerMagic))
		switch {
		case !ok || len(head) < len(headerMagic):
			note = fmt.Sprintf("The header of %s could not be read.", path)
		case string(head) != headerMagic:
			raw = fmt.Sprintf("%s is not a SQLite database: it starts with %x.", path, head)
			note = fmt.Sprintf("The header of %s is damaged, starting with %x, so SQLite read the file through its write-ahead log.", path,
				head)
		}
	}
	if raw == "" && size < leastPage {
		raw = fmt.Sprintf("%s holds %d bytes, too few for a SQLite database.", path, size)
		if size == 0 {
			raw = fmt.Sprintf("%s is empty.", path)
		}
		note = fmt.Sprintf("The main file %s holds only %d bytes, so SQLite read it through its write-ahead log.", path, size)
	}
	scanned := size
	if raw != "" {
		if !served {
			out.Valid, out.Message = Bad, raw
			return out
		}
		var pages, pageSize int64
		err := readOnly(ctx, path, checkWait, func(conn *sql.Conn) error {
			if err := conn.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
				return err
			}
			return conn.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize)
		})
		switch {
		case err != nil:
			text := fmt.Sprintf("SQLite could not count the pages of %s: %s.", path, cited(err))
			out.Valid, out.Message = judged(err), withNote(note, text)
			return out
		case pages == 0:
			out.Valid, out.Message = Bad, raw+" Its write-ahead log holds no page SQLite can read."
			return out
		}
		scanned = max(size, pages*pageSize)
	}
	if limit > 0 && scanned > limit {
		err := readOnly(ctx, path, checkWait, func(conn *sql.Conn) error {
			var version, objects int64
			if err := conn.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version); err != nil {
				return err
			}
			return conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&objects)
		})
		if err != nil {
			text := fmt.Sprintf("The schema check of %s could not run: %s.", path, cited(err))
			if fromSQLite(err) {
				text = fmt.Sprintf("The schema of %s could not be read: %s.", path, cited(err))
			}
			out.Valid, out.Message = judged(err), withNote(note, text)
			return out
		}
		text := fmt.Sprintf("%s holds %d bytes, more than the limit of %d, so its schema was read in place of the full integrity check.",
			path, scanned, limit)
		out.Valid, out.Message = Good, withNote(note, text)
		return out
	}
	if pragma {
		var found []string
		err := readOnly(ctx, path, checkWait, func(conn *sql.Conn) error {
			rows, err := conn.QueryContext(ctx, "PRAGMA integrity_check")
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					return err
				}
				found = append(found, line)
			}
			return rows.Err()
		})
		switch {
		case err != nil:
			text := fmt.Sprintf("The integrity check of %s could not run: %s.", path, cited(err))
			if fromSQLite(err) {
				text = fmt.Sprintf("SQLite can't open %s: %s.", path, cited(err))
			}
			out.Valid, out.Message = judged(err), withNote(note, text)
		case len(found) == 1 && found[0] == "ok":
			out.Valid, out.Message = Good, withNote(note, fmt.Sprintf("The integrity check of %s passed.", path))
		case len(found) == 0:
			out.Valid, out.Message = Bad, fmt.Sprintf("The integrity check of %s failed without a finding.", path)
		default:
			out.Valid, out.Message = Bad, fmt.Sprintf("The integrity check of %s failed: %s.", path,
				strings.Join(found[:min(len(found), integrityShown)], "; "))
		}
		return out
	}
	if note != "" {
		out.Valid, out.Message = Unknown, note
		return out
	}
	out.Valid, out.Message = Good, fmt.Sprintf("%s is large enough to hold a SQLite database.", path)
	if header {
		out.Message = fmt.Sprintf("%s starts with the SQLite header.", path)
	}
	return out
}

// Verify returns why the database at path can't be used, or nil when Check finds it Good with its header and its integrity check. A
// verdict of Unknown is an error that says to try again, since the file could not be read at the moment
func Verify(ctx context.Context, path string, limit int64) error {
	verdict := Check(ctx, path, true, true, limit)
	switch verdict.Valid {
	case Good:
		return nil
	case Bad:
		return errors.New(verdict.Message)
	}
	return fmt.Errorf("%s SQLite could not judge the file at the moment, so try again in a moment.", verdict.Message)
}

// walServes reports whether a write-ahead log SQLite may still read committed pages from is beside the database at path: the log beside
// the file the path leads to, since SQLite keeps it there, holds bytes. A log that can't be looked at may hold them
func walServes(path string) bool {
	info, err := os.Stat(fsx.Resolved(path) + "-wal")
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	return err != nil || info.Size() > 0
}

// readOnly runs read on one connection to the database at path that can't write, which waits up to wait for a connection that holds the
// database
func readOnly(ctx context.Context, path string, wait time.Duration, read func(*sql.Conn) error) error {
	uri, err := URI(path, "mode=ro&_pragma=busy_timeout("+strconv.FormatInt(wait.Milliseconds(), 10)+")")
	if err != nil {
		return err
	}
	conn, release, err := open(ctx, uri)
	if err != nil {
		return err
	}
	defer release()
	return read(conn)
}

// judged returns what a failure of SQLite on a file says of its bytes: Bad for SQLITE_NOTADB and SQLITE_CORRUPT, and Unknown for every
// other failure, such as a file that can't be opened, a connection that holds it, or a context that ended, none of which proves the bytes
// wrong
func judged(err error) Tri {
	var problem *sqlite.Error
	if errors.As(err, &problem) {
		switch problem.Code() & 0xff {
		case sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_CORRUPT:
			return Bad
		}
	}
	return Unknown
}

// fromSQLite reports whether SQLite gave the error
func fromSQLite(err error) bool {
	var problem *sqlite.Error
	return errors.As(err, &problem)
}

// withNote returns the text after the note, when there is one
func withNote(note, text string) string {
	if note == "" {
		return text
	}
	return note + " " + text
}

// cited returns the error's text without a period at its end, to quote inside a sentence
func cited(err error) string {
	return strings.TrimSuffix(err.Error(), ".")
}
