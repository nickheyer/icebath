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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// raisedBy runs the statement on the database and returns the error SQLite raised for it. The test fails when SQLite raised none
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

// scratch returns the path of a new database file in the test folder, made with the statements on one connection
func scratch(t *testing.T, statements ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scratch.db")
	db := openDB(t, "file:"+path)
	run := execer(t, db)
	for _, statement := range statements {
		run(statement)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// smashRoot overwrites the root page of the table in the database at path, which is real damage to that table alone. The file has no
// write-ahead log left when this runs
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

// sqliteFull returns SQLITE_FULL from a database that may not grow past the pages it has
func sqliteFull(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE t(a)`)
	db := openDB(t, "file:"+path)
	execer(t, db)(`PRAGMA max_page_count = 2`)
	return path, raisedBy(t, db, `INSERT INTO t VALUES (randomblob(100000))`)
}

// sqliteBusy returns SQLITE_BUSY from a write that does not wait while another connection holds the write lock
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

// sqliteForeignKey returns SQLITE_CONSTRAINT_FOREIGNKEY from a row that names a parent that is not there
func sqliteForeignKey(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE p(id TEXT PRIMARY KEY)`, `CREATE TABLE c(p TEXT REFERENCES p(id))`)
	return path, raisedBy(t, openDB(t, "file:"+path+"?_pragma=foreign_keys(1)"), `INSERT INTO c VALUES ('missing')`)
}

// sqliteReadOnly returns SQLITE_READONLY from a write on a connection opened for reads
func sqliteReadOnly(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE t(a)`)
	return path, raisedBy(t, openDB(t, "file:"+path+"?mode=ro"), `INSERT INTO t VALUES (1)`)
}

// sqliteCantOpen returns SQLITE_CANTOPEN from a read of a file that is not there, on a connection that may not create it
func sqliteCantOpen(t *testing.T) (string, error) {
	path := filepath.Join(t.TempDir(), "missing.db")
	return path, raisedBy(t, openDB(t, "file:"+path+"?mode=ro"), `SELECT 1`)
}

// sqliteNotADatabase returns SQLITE_NOTADB from a file that does not start the way a database does
func sqliteNotADatabase(t *testing.T) (string, error) {
	path := filepath.Join(t.TempDir(), "garbage.db")
	if err := os.WriteFile(path, bytes.Repeat([]byte("this is not sqlite"), 512), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, raisedBy(t, openDB(t, "file:"+path), `SELECT name FROM sqlite_master`)
}

// sqliteCorrupt returns SQLITE_CORRUPT from a read of a table whose root page is damaged
func sqliteCorrupt(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE t(a)`, `INSERT INTO t VALUES (1), (2), (3)`)
	smashRoot(t, path, "t")
	return path, raisedBy(t, openDB(t, "file:"+path), `SELECT a FROM t`)
}

// sqliteMalformedSchema returns SQLite's report of a malformed schema catalog from a file whose catalog holds a table it can't parse
func sqliteMalformedSchema(t *testing.T) (string, error) {
	path := scratch(t, `CREATE TABLE t(a)`, `PRAGMA writable_schema = ON`, `UPDATE sqlite_master SET sql = 'CREATE TABLE t(a' WHERE name = 't'`)
	return path, raisedBy(t, openDB(t, "file:"+path), `SELECT name FROM sqlite_master`)
}

// sqliteIndexCorrupt returns SQLITE_CORRUPT_VTAB from a search of a full-text index whose structure record is damaged
func sqliteIndexCorrupt(t *testing.T) (string, error) {
	path := scratch(t, `CREATE VIRTUAL TABLE ft USING fts5(a)`, `INSERT INTO ft VALUES ('hello world')`,
		`UPDATE ft_data SET block = X'FFFFFFFFFFFFFFFFFFFFFFFF' WHERE id = 10`)
	return path, raisedBy(t, openDB(t, "file:"+path), `SELECT rowid FROM ft WHERE ft MATCH 'hello'`)
}

// Each failure SQLite raises crosses the store boundary as its own kind, the SQLite error still in its chain and a sentence that names
// the database, and only structural damage latches the file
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
				t.Fatalf("the SQLite failure has code %d (%v), and the case needs %d: %v", got, ok, c.code, raised)
			}
			if cause := classify(raised); cause != c.cause {
				t.Errorf("SQLite's failure classifies as %s, and the bucket is %s", cause, c.cause)
			}
			err := translate(path, raised)
			stored, ok := errors.AsType[*fault.StoreError](err)
			if !ok {
				t.Fatalf("translate returned %T %v, not a store error", err, err)
			}
			if stored.Kind != c.kind {
				t.Errorf("translate gave the kind %q, and the kind is %q", stored.Kind.Error(), c.kind.Error())
			}
			if !errors.Is(err, c.kind) || !errors.Is(err, fault.ErrPersistence) {
				t.Errorf("errors.Is does not match %v to its kind and the family root", err)
			}
			if problem, ok := errors.AsType[*sqlite.Error](err); !ok || problem.Code() != c.code && problem.Code()&0xff != c.code {
				t.Errorf("the SQLite error is not in the chain of %v", err)
			}
			if !strings.Contains(err.Error(), filepath.Dir(path)) {
				t.Errorf("the sentence %q does not name the database", err.Error())
			}
			if cause := classify(err); cause != c.cause {
				t.Errorf("the translated error classifies as %s, and the bucket is %s", cause, c.cause)
			}
			if _, ok := latched(path); ok != c.latches {
				t.Errorf("translate left the latch %v, and the latch is %v", ok, c.latches)
			}
			if again := translate(path, err); again != err {
				t.Errorf("translate changed an error that was already in the family: %v", again)
			}
		})
	}
}

// Contention carries the busy reason and is a transient failure, and a full disk is transient too, while damage is not
func TestTranslatedKindsKeepTheirFamily(t *testing.T) {
	t.Parallel()
	path, busy := sqliteBusy(t)
	err := translate(path, busy)
	if stored, _ := errors.AsType[*fault.StoreError](err); stored == nil || stored.Reason != fault.ReasonBusy {
		t.Fatalf("contention lost its busy reason: %v", err)
	}
	if !errors.Is(err, fault.ErrTransient) || !contention(err) || !locked(busy) {
		t.Errorf("contention is not a transient wait for another writer: %v", err)
	}
	path, full := sqliteFull(t)
	if err := translate(path, full); !errors.Is(err, fault.ErrTransient) || !diskFull(err) || !diskFull(full) {
		t.Errorf("a full disk is not a transient full disk: %v", err)
	}
	path, corrupt := sqliteCorrupt(t)
	t.Cleanup(func() { unlatch(path) })
	if err := translate(path, corrupt); errors.Is(err, fault.ErrTransient) || !errors.Is(err, fault.ErrPermanent) {
		t.Errorf("damage is retried as a transient failure: %v", err)
	}
}

// A search index that loses the race for its own settings while it connects keeps SQLITE_BUSY and says only that its constructor failed,
// and the code decides: a wait for another writer, never damage (upstream test_write_lock_patience, the vtable constructor case)
func TestBusyIndexConstructorIsContention(t *testing.T) {
	t.Parallel()
	path := scratch(t, `PRAGMA journal_mode = DELETE`, `CREATE VIRTUAL TABLE messages_fts USING fts5(content)`)
	reader := openDB(t, "file:"+path+"?_pragma=busy_timeout(50)")
	reader.SetMaxOpenConns(1)
	var tables int
	// The reader reads the schema first, so its next statement connects the index while the other connection has the file alone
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
		t.Fatalf("the index answered code %d (%v): %v", got, ok, raised)
	}
	if !locked(raised) || !contention(raised) || classify(raised) != fault.CauseLocked || indexScoped(raised) || structural(raised) {
		t.Fatalf("a busy index constructor classifies as %s", classify(raised))
	}
	if err := translate(path, raised); !errors.Is(err, fault.ErrContention) || !errors.Is(err, fault.ErrTransient) {
		t.Fatalf("a busy index constructor translates to %v", err)
	}
}

// An error SQLite did not raise, and nil, pass through translate unchanged
func TestTranslateLeavesOtherErrors(t *testing.T) {
	t.Parallel()
	plain := errors.New("bad input")
	if got := translate("/a/b.db", plain); got != plain {
		t.Errorf("translate changed an error SQLite did not raise: %v", got)
	}
	if got := translate("/a/b.db", nil); got != nil {
		t.Errorf("translate made %v from nil", got)
	}
}

// A declared cause answers first, then a known result code, then the words in the upstream order: corruption before the disk words,
// because a report of a malformed image holds the word disk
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
		t.Error("damage that says busy is taken for contention")
	}
	if !contention(fault.Contention("anything", nil)) || !contention(errors.New("database table is locked")) {
		t.Error("contention is not taken for contention")
	}
	if contention(errors.New("no such table: sessions")) {
		t.Error("a missing table is taken for contention")
	}
	if schemaMalformed(errors.New("malformed database schema (x)")) {
		t.Error("words SQLite did not raise are taken for a malformed catalog")
	}
	if !noMoreRows(errors.New("no more rows available")) || noMoreRows(errors.New("no such row")) {
		t.Error("the step SQLite gave up on an appended log is not told apart")
	}
}

// The words of a full disk, a quota and SQLITE_FULL count, and words of other failures do not
func TestDiskFullWords(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"database or disk is full", "disk full: session storage could not be written", "ENOSPC writing state.db",
		"This is often a full disk, free some space", "Disk quota exceeded"} {
		if !diskFull(errors.New(text)) {
			t.Errorf("%q is not taken for a full disk", text)
		}
	}
	for _, text := range []string{"network timeout", "session not found", "session storage could not be written: permission denied"} {
		if diskFull(errors.New(text)) {
			t.Errorf("%q is taken for a full disk", text)
		}
	}
	if diskFull(nil) || !diskFull(&fault.StoreError{Kind: fault.ErrDiskFull, Text: "anything"}) {
		t.Error("diskFull does not answer by the kind first")
	}
}

// The sentence of every kind with a cause, read as plain text, keeps the bucket of its kind, and so does every sentence the store writes
// for a kind, so an error that crossed a process boundary as words is placed the way the error itself is
func TestEveryStoreSentenceKeepsItsBucket(t *testing.T) {
	t.Parallel()
	for _, kind := range []*fault.Kind{fault.ErrRowMissing, fault.ErrCompressionClosed, fault.ErrCompressionBusy, fault.ErrCompressionInProgress,
		fault.ErrTurnLeaseLost, fault.ErrTransient, fault.ErrContention, fault.ErrDiskFull, fault.ErrCorrupt, fault.ErrQuarantined,
		fault.ErrMalformedSchema, fault.ErrIndexCorrupt, fault.ErrReplaced, fault.ErrDeletedWAL} {
		if got := classify(errors.New(kind.Error())); got != kind.Cause() {
			t.Errorf("the sentence %q classifies as %s, and its kind is %s", kind.Error(), got, kind.Cause())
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
			t.Errorf("the sentence %q classifies as %s, want %s", c.text, got, c.want)
		}
	}
}

// The errors that stop writes on a replaced file or a lost log generation match ErrHalted and their kinds, so the agent sets its
// unsaved messages aside on both, and the lost log names the database
func TestHaltingErrorsMatchTheirKinds(t *testing.T) {
	t.Parallel()
	gone := replaced()
	if !errors.Is(gone, sessions.ErrHalted) || !errors.Is(gone, fault.ErrReplaced) || classify(gone) != fault.CauseReplaced {
		t.Errorf("a replaced file stops writes with %v", gone)
	}
	lost := lostLog("/data/sessions.db")
	if !errors.Is(lost, sessions.ErrHalted) || !errors.Is(lost, fault.ErrDeletedWAL) || !errors.Is(lost, fault.ErrReplaced) {
		t.Errorf("a lost log generation stops writes with %v", lost)
	}
	if classify(lost) != fault.CauseDeletedWAL || !strings.Contains(lost.Error(), "/data/sessions.db") {
		t.Errorf("a lost log generation reads %q and classifies as %s", lost.Error(), classify(lost))
	}
}
