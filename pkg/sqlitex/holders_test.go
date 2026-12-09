package sqlitex

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// foreignTestDatabase makes a database at path with one table that holds the marker
func foreignTestDatabase(t *testing.T, path, marker string) {
	t.Helper()
	uri, err := URI(path, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range []string{"CREATE TABLE marks (mark TEXT)", "INSERT INTO marks VALUES ('" + marker + "')"} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s on %s failed: %v", statement, path, err)
		}
	}
}

// A folder whose name holds the characters a URI gives a meaning of its own opens the database in it, never one cut short at the first of
// them (upstream read_only_db_uri)
func TestURIEscapesTheCharactersOfAURI(t *testing.T) {
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "marks.db")
	foreignTestDatabase(t, path, "inside")
	uri, err := URI(path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(uri, "%23") || !strings.Contains(uri, "%2520") || !strings.HasSuffix(uri, "?mode=ro") {
		t.Fatalf("URI(%q) = %q; want # and %% escaped and the query after them", path, uri)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mark string
	if err := db.QueryRow("SELECT mark FROM marks").Scan(&mark); err != nil || mark != "inside" {
		t.Fatalf("the database opened through %q read %q, %v; want the marker inside", uri, mark, err)
	}
}

// A process is named with the base name of its program and its arguments, or as having no command line when the system gives none
func TestDescribeNamesAProcess(t *testing.T) {
	own := os.Getpid()
	described := Describe(own)
	argv := Argv(own)
	if len(argv) == 0 {
		if want := "PID " + strconv.Itoa(own) + " (command line unavailable)"; described != want {
			t.Fatalf("Describe(%d) = %q; want %q", own, described, want)
		}
		return
	}
	want := "PID " + strconv.Itoa(own) + " (" + filepath.Base(argv[0])
	if !strings.HasPrefix(described, want) || strings.Contains(described, "  ") {
		t.Fatalf("Describe(%d) = %q; want it to start %q with single spaces", own, described, want)
	}
}

// The program this process runs is told by the base name of a command line's first word, without regard to case or a .exe ending
func TestSameProgram(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSuffix(filepath.Base(exe), ".exe")
	for _, test := range []struct {
		argv []string
		want bool
	}{
		{[]string{exe, "serve"}, true},
		{[]string{filepath.Join("elsewhere", strings.ToUpper(base)+".EXE")}, true},
		{[]string{"another-program", base}, false},
		{[]string{""}, false},
		{nil, false},
	} {
		if got := SameProgram(test.argv); got != test.want {
			t.Errorf("SameProgram(%q) = %v; want %v", test.argv, got, test.want)
		}
	}
}

// A zero device or a zero file number is an identity the file system did not report, and only both other than zero are known (upstream
// stat_db_file_identity)
func TestForeignKnownNeedsBothParts(t *testing.T) {
	for _, c := range []struct {
		dev, ino uint64
		known    bool
	}{{0, 0, false}, {0, 7, false}, {7, 0, false}, {7, 9, true}} {
		if got := foreignKnown(c.dev, c.ino); got != c.known {
			t.Errorf("the identity %d:%d reads as known %v, want %v", c.dev, c.ino, got, c.known)
		}
	}
}

// Foreign never lists this process, which holds the database open itself
func TestForeignLeavesThisProcessOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "own.db")
	foreignTestDatabase(t, path, "own")
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, holder := range Foreign(path, nil) {
		if holder.PID == os.Getpid() {
			t.Fatalf("Foreign listed this process: %+v", holder)
		}
	}
}

// The live writer check counts a connection that is writing, in this process too, and passes a quiet, a missing and a damaged file once
// the scan of other processes finds nothing (upstream live_writer_holds_db)
func TestLiveWriter(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "live.db")
	foreignTestDatabase(t, path, "live")
	quiet := len(Foreign(path, nil)) == 0
	if got := LiveWriter(ctx, path, nil); got == quiet {
		t.Fatalf("LiveWriter on a quiet database = %v; want %v", got, !quiet)
	}
	uri, err := URI(path, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	writer, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	for _, statement := range []string{"BEGIN IMMEDIATE", "INSERT INTO marks VALUES ('pending')"} {
		if _, err := writer.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if !LiveWriter(ctx, path, nil) {
		t.Fatal("LiveWriter = false while a connection holds a write transaction on the database")
	}
	if _, err := writer.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if got := LiveWriter(ctx, path, nil); got == quiet {
		t.Fatalf("LiveWriter after the write ended = %v; want %v", got, !quiet)
	}
	missing := filepath.Join(dir, "missing.db")
	if got := LiveWriter(ctx, missing, nil); got != (len(Foreign(missing, nil)) > 0) {
		t.Fatalf("LiveWriter on a missing file = %v; want it to follow the scan alone", got)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("LiveWriter made the missing database")
	}
	damaged := filepath.Join(dir, "damaged.db")
	if err := os.WriteFile(damaged, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LiveWriter(ctx, damaged, nil); got != (len(Foreign(damaged, nil)) > 0) {
		t.Fatalf("LiveWriter on a damaged file = %v; want it to follow the scan alone", got)
	}
}
