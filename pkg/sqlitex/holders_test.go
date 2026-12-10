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

// foreignTestDatabase creates a SQLite database at path with a single row containing marker.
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

// TestURIEscapesTheCharactersOfAURI verifies URI escapes reserved URI characters such as #, %, and ?.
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
		t.Fatalf("URI(%q) = %q; expected escaped # and %% with query suffix", path, uri)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mark string
	if err := db.QueryRow("SELECT mark FROM marks").Scan(&mark); err != nil || mark != "inside" {
		t.Fatalf("query via %q returned (%q, %v); expected \"inside\"", uri, mark, err)
	}
}

// TestDescribeNamesAProcess verifies Describe formats PID with its command line or fallback string.
func TestDescribeNamesAProcess(t *testing.T) {
	own := os.Getpid()
	described := Describe(own)
	argv := Argv(own)
	if len(argv) == 0 {
		if want := "PID " + strconv.Itoa(own) + " (command line unavailable)"; described != want {
			t.Fatalf("Describe(%d) = %q; expected %q", own, described, want)
		}
		return
	}
	want := "PID " + strconv.Itoa(own) + " (" + filepath.Base(argv[0])
	if !strings.HasPrefix(described, want) || strings.Contains(described, "  ") {
		t.Fatalf("Describe(%d) = %q; expected prefix %q with single spaces", own, described, want)
	}
}

// TestSameProgram verifies SameProgram compares executable base names case-insensitively and ignores .exe.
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
			t.Errorf("SameProgram(%q) = %v; expected %v", test.argv, got, test.want)
		}
	}
}

// TestForeignKnownNeedsBothParts verifies foreignKnown requires both device and inode to be non-zero.
func TestForeignKnownNeedsBothParts(t *testing.T) {
	for _, c := range []struct {
		dev, ino uint64
		known    bool
	}{{0, 0, false}, {0, 7, false}, {7, 0, false}, {7, 9, true}} {
		if got := foreignKnown(c.dev, c.ino); got != c.known {
			t.Errorf("foreignKnown(%d, %d) = %v; expected %v", c.dev, c.ino, got, c.known)
		}
	}
}

// TestForeignLeavesThisProcessOut verifies Foreign never reports the current process.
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
			t.Fatalf("Foreign listed current process: %+v", holder)
		}
	}
}

// TestLiveWriter verifies LiveWriter detects active write transactions and treats idle, missing, or corrupt files according to Foreign.
func TestLiveWriter(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "live.db")
	foreignTestDatabase(t, path, "live")
	quiet := len(Foreign(path, nil)) == 0
	if got := LiveWriter(ctx, path, nil); got == quiet {
		t.Fatalf("LiveWriter on idle database = %v; expected %v", got, !quiet)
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
		t.Fatal("LiveWriter = false during open write transaction")
	}
	if _, err := writer.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if got := LiveWriter(ctx, path, nil); got == quiet {
		t.Fatalf("LiveWriter after rollback = %v; expected %v", got, !quiet)
	}
	missing := filepath.Join(dir, "missing.db")
	if got := LiveWriter(ctx, missing, nil); got != (len(Foreign(missing, nil)) > 0) {
		t.Fatalf("LiveWriter on missing file = %v; expected Foreign result", got)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("LiveWriter created missing database file")
	}
	damaged := filepath.Join(dir, "damaged.db")
	if err := os.WriteFile(damaged, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LiveWriter(ctx, damaged, nil); got != (len(Foreign(damaged, nil)) > 0) {
		t.Fatalf("LiveWriter on damaged file = %v; expected Foreign result", got)
	}
}
