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

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const (
	// stagedLimit is the byte threshold above which Check inspects schema_version and sqlite_master instead of running a full integrity_check.
	stagedLimit int64 = 2 << 30
	// integrityShown limits how many integrity_check error lines are included in Verdict.Message.
	integrityShown = 5
	// checkWait is the busy timeout for read-only verification queries.
	checkWait = time.Second
)

// Tri represents the three-state result of a database verification check.
type Tri int

const (
	// Unknown indicates SQLite could not read the file (e.g., locked, unreadable, or canceled) so validity is indeterminate.
	Unknown Tri = iota
	// Good indicates all enabled checks passed.
	Good
	// Bad indicates the path is missing, not a regular file, too small, or failed header/integrity verification.
	Bad
)

// Verdict describes the outcome of Check.
type Verdict struct {
	Valid Tri
	// Message summarizes the check result.
	Message string
	// Size is the main file byte length when Sized is true.
	Size  int64
	Sized bool
}

// Check verifies path by checking existence, size, optional SQLite magic header, and optional PRAGMA integrity_check (falling back to a schema query above limit).
// If the main file is non-empty but truncated or has a damaged header while a non-empty WAL exists, Check verifies via SQLite using the WAL before judging.
// Header reads preserve active POSIX locks in this process.
func Check(ctx context.Context, path string, header, pragma bool, limit int64) Verdict {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Verdict{Valid: Bad, Message: fmt.Sprintf("File does not exist at %s.", path)}
	case err != nil:
		return Verdict{Valid: Bad, Message: fmt.Sprintf("Cannot stat %s: %s.", path, cited(err))}
	}
	out := Verdict{Size: info.Size(), Sized: true}
	if !info.Mode().IsRegular() {
		out.Valid, out.Message = Bad, fmt.Sprintf("%s is not a regular file.", path)
		return out
	}
	size := info.Size()
	served := pragma && size > 0 && walServes(path)
	// raw records main-file defects; note prefixes SQLite verdicts when falling back through a WAL or skipping headerOf.
	var raw, note string
	if header && size >= HeaderSize {
		head, ok := headerOf(path, len(headerMagic))
		switch {
		case !ok || len(head) < len(headerMagic):
			note = fmt.Sprintf("Header of %s could not be read.", path)
		case string(head) != headerMagic:
			raw = fmt.Sprintf("%s is not a SQLite database (starts with %x).", path, head)
			note = fmt.Sprintf("Header of %s is damaged (starts with %x); reading via write-ahead log.", path, head)
		}
	}
	if raw == "" && size < leastPage {
		raw = fmt.Sprintf("%s is %d bytes, below the SQLite minimum.", path, size)
		if size == 0 {
			raw = fmt.Sprintf("%s is empty.", path)
		}
		note = fmt.Sprintf("Main file %s is only %d bytes; reading via write-ahead log.", path, size)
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
			text := fmt.Sprintf("SQLite could not count pages in %s: %s.", path, cited(err))
			out.Valid, out.Message = judged(err), withNote(note, text)
			return out
		case pages == 0:
			out.Valid, out.Message = Bad, raw+" Its write-ahead log contains no readable pages."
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
			text := fmt.Sprintf("Schema check for %s failed to run: %s.", path, cited(err))
			if fromSQLite(err) {
				text = fmt.Sprintf("Schema of %s could not be read: %s.", path, cited(err))
			}
			out.Valid, out.Message = judged(err), withNote(note, text)
			return out
		}
		text := fmt.Sprintf("%s is %d bytes (above %d-byte limit); verified schema instead of full integrity check.",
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
			text := fmt.Sprintf("Integrity check for %s failed to run: %s.", path, cited(err))
			if fromSQLite(err) {
				text = fmt.Sprintf("SQLite cannot open %s: %s.", path, cited(err))
			}
			out.Valid, out.Message = judged(err), withNote(note, text)
		case len(found) == 1 && found[0] == "ok":
			out.Valid, out.Message = Good, withNote(note, fmt.Sprintf("Integrity check for %s passed.", path))
		case len(found) == 0:
			out.Valid, out.Message = Bad, fmt.Sprintf("Integrity check for %s failed with no output.", path)
		default:
			out.Valid, out.Message = Bad, fmt.Sprintf("Integrity check for %s failed: %s.", path,
				strings.Join(found[:min(len(found), integrityShown)], "; "))
		}
		return out
	}
	if note != "" {
		out.Valid, out.Message = Unknown, note
		return out
	}
	out.Valid, out.Message = Good, fmt.Sprintf("%s meets the minimum SQLite file size.", path)
	if header {
		out.Message = fmt.Sprintf("%s starts with a valid SQLite header.", path)
	}
	return out
}

// Verify runs a full Check on path (up to limit) and returns nil on Good, an error on Bad, or a retryable error on Unknown.
func Verify(ctx context.Context, path string, limit int64) error {
	verdict := Check(ctx, path, true, true, limit)
	switch verdict.Valid {
	case Good:
		return nil
	case Bad:
		return errors.New(verdict.Message)
	}
	return fmt.Errorf("%s SQLite could not verify the file right now; try again shortly.", verdict.Message)
}

// walServes reports whether a non-empty or unreadable WAL file exists beside the resolved path.
func walServes(path string) bool {
	info, err := os.Stat(fsx.Resolved(path) + "-wal")
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	return err != nil || info.Size() > 0
}

// readOnly opens a read-only SQLite connection to path with busy timeout wait and passes it to read.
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

// judged maps SQLITE_NOTADB and SQLITE_CORRUPT to Bad, and all other SQLite or context errors to Unknown.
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

// fromSQLite reports whether err is a *sqlite.Error.
func fromSQLite(err error) bool {
	var problem *sqlite.Error
	return errors.As(err, &problem)
}

// withNote prepends note to text when non-empty.
func withNote(note, text string) string {
	if note == "" {
		return text
	}
	return note + " " + text
}

// cited strips a trailing period from err.Error() for embedding in a sentence.
func cited(err error) string {
	return strings.TrimSuffix(err.Error(), ".")
}
