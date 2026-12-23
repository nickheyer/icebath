package sessions

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modernc.org/sqlite"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// raisedBy executes query on db and fails if SQLite returns no error.
func raisedBy(t *testing.T, db *sql.DB, query string) error {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query)
	if err == nil {
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
	}
	if err == nil {
		t.Fatalf("%s raised no error", query)
	}
	return err
}

// scratch creates a new temporary database file initialized by the given SQL statements, written without waiting for the disk.
func scratch(t *testing.T, statements ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scratch.db")
	db := openDB(t, unsynced("file:"+path))
	run := execer(t, db)
	for _, statement := range statements {
		run(statement)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// smashRoot corrupts the root page of a single table in path (assuming no WAL file remains).
func smashRoot(t *testing.T, path, table string) {
	t.Helper()
	db := openDB(t, "file:"+path+"?mode=ro")
	var size, root int64
	if err := db.QueryRowContext(t.Context(), `PRAGMA page_size`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT rootpage FROM sqlite_master WHERE name = ?`, table).Scan(&root); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef}, int(size/4)), size*(root-1)); err != nil {
		t.Fatal(err)
	}
}

// sqliteFull triggers SQLITE_FULL on a database constrained to its current page count.
func sqliteFull(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE t(a)`)
	db := openDB(t, "file:"+path)
	execer(t, db)(`PRAGMA max_page_count = 2`)
	return path, raisedBy(t, db, `INSERT INTO t VALUES (randomblob(100000))`)
}

// sqliteBusy triggers SQLITE_BUSY from an unwaited concurrent write while another connection locks the database.
func sqliteBusy(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE t(a)`)
	holder := openDB(t, "file:"+path+"?_txlock=immediate")
	tx, err := holder.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	return path, raisedBy(t, openDB(t, "file:"+path+"?_pragma=busy_timeout(0)"), `INSERT INTO t VALUES (1)`)
}

// sqliteForeignKey triggers SQLITE_CONSTRAINT_FOREIGNKEY by inserting a row referencing a missing parent.
func sqliteForeignKey(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE p(id TEXT PRIMARY KEY)`, `CREATE TABLE c(p TEXT REFERENCES p(id))`)
	return path, raisedBy(t, openDB(t, "file:"+path+"?_pragma=foreign_keys(1)"), `INSERT INTO c VALUES ('missing')`)
}

// sqliteReadOnly triggers SQLITE_READONLY by attempting a write on a read-only connection.
func sqliteReadOnly(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE t(a)`)
	return path, raisedBy(t, openDB(t, "file:"+path+"?mode=ro"), `INSERT INTO t VALUES (1)`)
}

// sqliteCantOpen triggers SQLITE_CANTOPEN by reading a missing file on a non-creating read-only connection.
func sqliteCantOpen(t *testing.T) (string, error) {
	path := filepath.Join(t.TempDir(), "missing.db")
	return path, raisedBy(t, openDB(t, "file:"+path+"?mode=ro"), `SELECT 1`)
}

// sqliteNotADatabase triggers SQLITE_NOTADB from a non-SQLite file header.
func sqliteNotADatabase(t *testing.T) (string, error) {
	path := filepath.Join(t.TempDir(), "garbage.db")
	if err := os.WriteFile(path, bytes.Repeat([]byte("this is not sqlite"), 512), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, raisedBy(t, openDB(t, "file:"+path), `SELECT name FROM sqlite_master`)
}

// sqliteCorrupt triggers SQLITE_CORRUPT by querying a table with a corrupted root page.
func sqliteCorrupt(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE t(a)`, `INSERT INTO t VALUES (1), (2), (3)`)
	smashRoot(t, path, "t")
	return path, raisedBy(t, openDB(t, "file:"+path), `SELECT a FROM t`)
}

// sqliteMalformedSchema triggers SQLite's malformed database schema error from an unparseable schema entry.
func sqliteMalformedSchema(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE t(a)`, `PRAGMA writable_schema = ON`, `UPDATE sqlite_master SET sql = 'CREATE TABLE t(a' WHERE name = 't'`)
	return path, raisedBy(t, openDB(t, "file:"+path), `SELECT name FROM sqlite_master`)
}

// sqliteIndexCorrupt triggers SQLITE_CORRUPT_VTAB by querying a damaged FTS virtual table.
func sqliteIndexCorrupt(t *testing.T) (string, error) {
	path := scratch(t, `CREATE VIRTUAL TABLE ft USING fts5(a)`, `INSERT INTO ft VALUES ('hello world')`,
		`UPDATE ft_data SET block = X'FFFFFFFFFFFFFFFFFFFFFFFF' WHERE id = 10`)
	return path, raisedBy(t, openDB(t, "file:"+path), `SELECT rowid FROM ft WHERE ft MATCH 'hello'`)
}

// SQLite errors cross the store boundary with expected Kind, wrapped source error, database path message, and corruption latch behavior.
func TestTranslateGivesEachSQLiteFailureItsKind(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		make    func(*testing.T) (string, error)
		code    int
		kind    *fault.Kind
		cause   fault.Cause
		latches bool
	}{
		{"a full disk", sqliteFull, codeFull, fault.ErrDiskFull, fault.CauseDisk, false},
		{"another writer", sqliteBusy, codeBusy, fault.ErrContention, fault.CauseLocked, false},
		{"a missing session row", sqliteForeignKey, codeForeignKey, fault.ErrPermanent, fault.CauseRowMissing, false},
		{"a read-only connection", sqliteReadOnly, codeReadOnly, fault.ErrPermanent, fault.CauseDisk, false},
		{"a file that can't be opened", sqliteCantOpen, codeCantOpen, fault.ErrUnavailable, fault.CauseUnknown, false},
		{"a file that is not a database", sqliteNotADatabase, codeNotADB, fault.ErrCorrupt, fault.CauseCorrupt, true},
		{"a damaged table", sqliteCorrupt, codeCorrupt, fault.ErrCorrupt, fault.CauseCorrupt, true},
		{"a malformed catalog", sqliteMalformedSchema, codeCorrupt, fault.ErrMalformedSchema, fault.CauseCorrupt, false},
		{"a damaged search index", sqliteIndexCorrupt, codeCorruptVTab, fault.ErrIndexCorrupt, fault.CauseIndex, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path, raised := c.make(t)
			t.Cleanup(func() { unlatch(path) })
			if got, ok := code(raised); !ok || got&0xff != c.code&0xff || c.code > 0xff && got != c.code {
				t.Fatalf("SQLite code = %d (%v), want %d: %v", got, ok, c.code, raised)
			}
			if cause := classify(raised); cause != c.cause {
				t.Errorf("SQLite error classified as %s, want %s", cause, c.cause)
			}
			err := translate(path, raised)
			stored, ok := errors.AsType[*fault.StoreError](err)
			if !ok {
				t.Fatalf("translate returned %T %v, want *fault.StoreError", err, err)
			}
			if stored.Kind != c.kind {
				t.Errorf("translate returned Kind %q, want %q", stored.Kind.Error(), c.kind.Error())
			}
			if !errors.Is(err, c.kind) || !errors.Is(err, fault.ErrPersistence) {
				t.Errorf("errors.Is(%v) did not match kind or ErrPersistence", err)
			}
			if problem, ok := errors.AsType[*sqlite.Error](err); !ok || problem.Code() != c.code && problem.Code()&0xff != c.code {
				t.Errorf("SQLite error missing from chain of %v", err)
			}
			if !strings.Contains(err.Error(), filepath.Dir(path)) {
				t.Errorf("error message %q omits database path", err.Error())
			}
			if cause := classify(err); cause != c.cause {
				t.Errorf("translated error classified as %s, want %s", cause, c.cause)
			}
			if _, ok := latched(path); ok != c.latches {
				t.Errorf("corruption latch = %v, want %v", ok, c.latches)
			}
			if again := translate(path, err); again != err {
				t.Errorf("translate altered existing StoreError: %v", again)
			}
		})
	}
}

// Contention and disk-full errors are transient, whereas corruption is non-transient and permanent.
func TestTranslatedKindsKeepTheirFamily(t *testing.T) {
	t.Parallel()
	path, busy := sqliteBusy(t)
	err := translate(path, busy)
	if stored, _ := errors.AsType[*fault.StoreError](err); stored == nil || stored.Reason != fault.ReasonBusy {
		t.Fatalf("contention missing ReasonBusy: %v", err)
	}
	if !errors.Is(err, fault.ErrTransient) || !contention(err) || !locked(busy) {
		t.Errorf("contention did not match transient/locked classification: %v", err)
	}
	path, full := sqliteFull(t)
	if err := translate(path, full); !errors.Is(err, fault.ErrTransient) || !diskFull(err) || !diskFull(full) {
		t.Errorf("disk-full error did not match transient/diskFull: %v", err)
	}
	path, corrupt := sqliteCorrupt(t)
	t.Cleanup(func() { unlatch(path) })
	if err := translate(path, corrupt); errors.Is(err, fault.ErrTransient) || !errors.Is(err, fault.ErrPermanent) {
		t.Errorf("corrupt error classified as transient: %v", err)
	}
}

// A busy FTS vtable constructor preserves SQLITE_BUSY code and classifies as contention rather than index corruption.
func TestBusyIndexConstructorIsContention(t *testing.T) {
	t.Parallel()
	path := scratch(t, `PRAGMA journal_mode = DELETE`, `CREATE VIRTUAL TABLE messages_fts USING fts5(content)`)
	reader := openDB(t, "file:"+path+"?_pragma=busy_timeout(50)")
	reader.SetMaxOpenConns(1)
	var tables int
	// Read the schema first so the next query connects the FTS vtable while the holder locks the database.
	if err := reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	holder, err := openDB(t, "file:"+path).Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.ExecContext(t.Context(), `BEGIN EXCLUSIVE`); err != nil {
		t.Fatal(err)
	}
	defer holder.ExecContext(t.Context(), `ROLLBACK`)
	raised := raisedBy(t, reader, `SELECT content FROM messages_fts`)
	if got, ok := code(raised); !ok || got&0xff != codeBusy || !strings.Contains(message(raised), "vtable constructor failed") {
		t.Fatalf("index returned code %d (%v): %v", got, ok, raised)
	}
	if !locked(raised) || !contention(raised) || classify(raised) != fault.CauseLocked || indexScoped(raised) || structural(raised) {
		t.Fatalf("busy index constructor classified as %s", classify(raised))
	}
	if err := translate(path, raised); !errors.Is(err, fault.ErrContention) || !errors.Is(err, fault.ErrTransient) {
		t.Fatalf("busy index constructor translated to %v", err)
	}
}

// Non-SQLite errors and nil pass through translate unmodified.
func TestTranslateLeavesOtherErrors(t *testing.T) {
	t.Parallel()
	plain := errors.New("bad input")
	if got := translate("/a/b.db", plain); got != plain {
		t.Errorf("translate modified non-SQLite error: %v", got)
	}
	if got := translate("/a/b.db", nil); got != nil {
		t.Errorf("translate(nil) = %v, want nil", got)
	}
}

// Classification checks typed cause, then result code, then ordered phrase matching (corruption before disk keywords).
func TestClassifyFollowsTheOrder(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err  error
		want fault.Cause
	}{
		{nil, fault.CauseUnknown},
		{fault.Contention("held", nil), fault.CauseLocked},
		{&fault.StoreError{Kind: fault.ErrDiskFull, Text: "no room"}, fault.CauseDisk},
		{&fault.StoreError{Kind: fault.ErrCorrupt, Text: "damaged"}, fault.CauseCorrupt},
		{&fault.StoreError{Kind: fault.ErrIndexCorrupt, Text: "index"}, fault.CauseIndex},
		{&fault.StoreError{Kind: fault.ErrReplaced, Text: "gone"}, fault.CauseReplaced},
		{&fault.StoreError{Kind: fault.ErrDeletedWAL, Text: "old wal"}, fault.CauseDeletedWAL},
		{&fault.RowMissing{Session: "s1"}, fault.CauseRowMissing},
		{&fault.NotFound{Entity: "session", Text: "database is locked"}, fault.CauseLocked},
		{&fault.StoreError{Kind: fault.ErrCorrupt, Text: "database is busy"}, fault.CauseCorrupt},
		{errors.New("database is locked"), fault.CauseLocked},
		{errors.New("database is busy"), fault.CauseLocked},
		{errors.New("database disk image is malformed"), fault.CauseCorrupt},
		{errors.New("fts5: corruption found reading blob 7 from table \"messages_fts\""), fault.CauseIndex},
		{errors.New("FOREIGN KEY constraint failed"), fault.CauseRowMissing},
		{errors.New("session is being compressed"), fault.CauseCompression},
		{errors.New("Session 's1' is closed by compression"), fault.CauseCompressionClosed},
		{errors.New("turn lease lost"), fault.CauseTurnLease},
		{errors.New("state.db was replaced underneath the gateway"), fault.CauseReplaced},
		{errors.New("No space left on device"), fault.CauseDisk},
		{errors.New("attempt to write a readonly database"), fault.CauseDisk},
		{errors.New("something else"), fault.CauseUnknown},
		{fmt.Errorf("the write failed: %w", errors.New("disk I/O error")), fault.CauseDisk},
	}
	for _, c := range cases {
		if got := classify(c.err); got != c.want {
			t.Errorf("classify(%v) = %s, want %s", c.err, got, c.want)
		}
	}
	if contention(&fault.StoreError{Kind: fault.ErrCorrupt, Text: "database is busy"}) {
		t.Error("corrupt error containing 'busy' treated as contention")
	}
	if !contention(fault.Contention("anything", nil)) || !contention(errors.New("database table is locked")) {
		t.Error("contention error not classified as contention")
	}
	if contention(errors.New("no such table: sessions")) {
		t.Error("missing table treated as contention")
	}
	if schemaMalformed(errors.New("malformed database schema (x)")) {
		t.Error("plain error misclassified as malformed schema")
	}
	if !noMoreRows(errors.New("no more rows available")) || noMoreRows(errors.New("no such row")) {
		t.Error("noMoreRows misclassified")
	}
}

// Disk-full, quota, and SQLITE_FULL messages match diskFull while unrelated disk/network errors do not.
func TestDiskFullWords(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"database or disk is full", "disk full: session storage could not be written", "ENOSPC writing state.db",
		"This is often a full disk, free some space", "Disk quota exceeded"} {
		if !diskFull(errors.New(text)) {
			t.Errorf("%q not detected as disk full", text)
		}
	}
	for _, text := range []string{"network timeout", "session not found", "session storage could not be written: permission denied"} {
		if diskFull(errors.New(text)) {
			t.Errorf("%q misclassified as disk full", text)
		}
	}
	if diskFull(nil) || !diskFull(&fault.StoreError{Kind: fault.ErrDiskFull, Text: "anything"}) {
		t.Error("diskFull did not prioritize typed ErrDiskFull")
	}
}

// Default kind messages and store error templates preserve their Cause bucket when serialized to plain text.
func TestEveryStoreSentenceKeepsItsBucket(t *testing.T) {
	t.Parallel()
	for _, kind := range []*fault.Kind{fault.ErrRowMissing, fault.ErrCompressionClosed, fault.ErrCompressionBusy, fault.ErrCompressionInProgress,
		fault.ErrTurnLeaseLost, fault.ErrTransient, fault.ErrContention, fault.ErrDiskFull, fault.ErrCorrupt, fault.ErrQuarantined,
		fault.ErrMalformedSchema, fault.ErrIndexCorrupt, fault.ErrReplaced, fault.ErrDeletedWAL} {
		if got := classify(errors.New(kind.Error())); got != kind.Cause() {
			t.Errorf("kind message %q classified as %s, want %s", kind.Error(), got, kind.Cause())
		}
	}
	path := "/home/someone/sessions.db"
	for _, c := range []struct {
		text string
		want fault.Cause
	}{
		{fmt.Sprintf(busyText, path), fault.CauseLocked},
		{fmt.Sprintf(heldHereText, "20 seconds"), fault.CauseLocked},
		{fmt.Sprintf(lockedText, "20 seconds"), fault.CauseLocked},
		{fmt.Sprintf(indexText, path, "database disk image is malformed"), fault.CauseIndex},
		{fmt.Sprintf(schemaText, path, "malformed database schema (t)"), fault.CauseCorrupt},
		{fmt.Sprintf(corruptText, path, "database disk image is malformed"), fault.CauseCorrupt},
		{fmt.Sprintf(deletedWALText, path), fault.CauseDeletedWAL},
		{replaced().Error(), fault.CauseReplaced},
		{fmt.Sprintf(fullText, filepath.Dir(path)), fault.CauseDisk},
		{fmt.Sprintf(diskText, path), fault.CauseDisk},
		{fmt.Sprintf(readOnlyText, path), fault.CauseDisk},
		{fmt.Sprintf(cantOpenText, path, filepath.Dir(path)), fault.CauseUnknown},
	} {
		if got := classify(errors.New(c.text)); got != c.want {
			t.Errorf("error message %q classified as %s, want %s", c.text, got, c.want)
		}
	}
}

// replaced and lostLog wrap ErrHalted and their specific fault kinds while lostLog includes the database path.
func TestHaltingErrorsMatchTheirKinds(t *testing.T) {
	t.Parallel()
	gone := replaced()
	if !errors.Is(gone, sessions.ErrHalted) || !errors.Is(gone, fault.ErrReplaced) || classify(gone) != fault.CauseReplaced {
		t.Errorf("replaced() = %v", gone)
	}
	lost := lostLog("/data/sessions.db")
	if !errors.Is(lost, sessions.ErrHalted) || !errors.Is(lost, fault.ErrDeletedWAL) || !errors.Is(lost, fault.ErrReplaced) {
		t.Errorf("lostLog() = %v", lost)
	}
	if classify(lost) != fault.CauseDeletedWAL || !strings.Contains(lost.Error(), "/data/sessions.db") {
		t.Errorf("lostLog() = %q (cause=%s)", lost.Error(), classify(lost))
	}
}
