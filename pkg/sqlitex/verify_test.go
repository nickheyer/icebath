package sqlitex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// checkDamaged makes a database at path whose rows table has a leaf page in the middle of the file damaged the way a torn write damages
// one: its cell pointers point past the end of the page
func checkDamaged(t *testing.T, path string) {
	t.Helper()
	copyDatabase(t, path, "delete", 3000)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	size := int(ParseHeader(data).PageSize)
	if size == 0 {
		t.Fatalf("%s has no page size in its header", path)
	}
	for at := len(data) / size / 2; at < len(data)/size; at++ {
		page := data[at*size : (at+1)*size]
		// A leaf page of a table starts with the type 13
		if page[0] != 13 {
			continue
		}
		for i := 8; i < 64; i++ {
			page[i] = 0xff
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("%s has no leaf page of a table in its second half", path)
}

// checkLogged makes a database at path that runs a write-ahead log, with its rows past the first only in the log, and returns the bytes
// of its main file and of its log at that moment, before the last connection closes and folds the log in
func checkLogged(t *testing.T, path string) ([]byte, []byte) {
	t.Helper()
	conn, release := walDatabase(t, path)
	defer release()
	// The first rows go into the main file, and every page the later rows change, the first page included, stays in the log
	walExec(t, conn, "PRAGMA wal_checkpoint(TRUNCATE)")
	walExec(t, conn, "PRAGMA wal_autocheckpoint=0")
	walExec(t, conn, "WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i + 1 FROM n WHERE i < 2000) INSERT INTO rows SELECT i FROM n")
	main, err := os.ReadFile(path)
	if err != nil || len(main) < leastPage {
		t.Fatalf("the main file of %s holds %d bytes: %v", path, len(main), err)
	}
	log, err := os.ReadFile(path + "-wal")
	if err != nil || len(log) == 0 {
		t.Fatalf("the log of %s holds %d bytes: %v", path, len(log), err)
	}
	return main, log
}

// Each kind of file gets the verdict and the reason the integrity policy gives it, with the size of the main file when it is there: a
// whole database, a missing file, files too small, zeroed or not a database, a header with nothing SQLite can read after it, a damaged
// leaf page, an empty file and a folder, with the full check and with a limit that leaves only the schema read
func TestCheckVerdicts(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	valid, logged := filepath.Join(dir, "valid.db"), filepath.Join(dir, "logged.db")
	copyDatabase(t, valid, "delete", 50)
	copyDatabase(t, logged, "wal", 50)
	damaged := filepath.Join(dir, "damaged.db")
	checkDamaged(t, damaged)
	folder := filepath.Join(dir, "folder")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"short.db":   headerMagic + strings.Repeat("\x00", 20),
		"tiny.db":    "SQLite",
		"empty.db":   "",
		"zeroed.db":  strings.Repeat("\x00", 4096),
		"garbage.db": strings.Repeat("\x01", 200),
		"header.db":  headerMagic + strings.Repeat("\xff", 4080),
	}
	for name, text := range files {
		writeFiles(t, map[string]string{filepath.Join(dir, name): text})
	}
	at := func(name string) string { return filepath.Join(dir, name) }
	cases := []struct {
		name, path string
		limit      int64
		want       Tri
		says       string
	}{
		{"whole", valid, 0, Good, "integrity check of"},
		{"whole with a log", logged, 0, Good, "passed"},
		{"whole over the limit", valid, 1, Good, "its schema was read in place of the full integrity check"},
		{"missing", at("missing.db"), 0, Bad, "There is no file at"},
		{"short", at("short.db"), 0, Bad, "holds 36 bytes, too few for a SQLite database"},
		{"tiny", at("tiny.db"), 0, Bad, "holds 6 bytes, too few"},
		{"empty", at("empty.db"), 0, Bad, "is empty"},
		{"zeroed", at("zeroed.db"), 0, Bad, "is not a SQLite database: it starts with " + strings.Repeat("00", 16)},
		{"garbage", at("garbage.db"), 0, Bad, "is not a SQLite database: it starts with " + strings.Repeat("01", 16)},
		{"zeroed over the limit", at("zeroed.db"), 1, Bad, "is not a SQLite database"},
		{"header only", at("header.db"), 0, Bad, "SQLite can't open"},
		{"header only over the limit", at("header.db"), 1, Bad, "could not be read"},
		{"damaged leaf", damaged, 0, Bad, damaged},
		{"damaged leaf over the limit", damaged, 200, Good, "in place of the full integrity check"},
		{"folder", folder, 0, Bad, "is not a file"},
	}
	for _, c := range cases {
		verdict := Check(ctx, c.path, true, true, c.limit)
		if verdict.Valid != c.want || !strings.Contains(verdict.Message, c.says) {
			t.Fatalf("%s: the verdict is %v with %q, and should be %v saying %q", c.name, verdict.Valid, verdict.Message, c.want, c.says)
		}
		info, err := os.Stat(c.path)
		switch {
		case err != nil && verdict.Sized:
			t.Fatalf("%s: a file that is not there has the size %d", c.name, verdict.Size)
		case err == nil && (!verdict.Sized || verdict.Size != info.Size()):
			t.Fatalf("%s: the verdict gives the size %d, %v, and the file has %d", c.name, verdict.Size, verdict.Sized, info.Size())
		}
	}
}

// Without the integrity check the verdict stands on the header and the size: a database that starts with the header, or that only has
// the size of one when the header goes unread, is Good, and a file that does not start with the header is Bad
func TestCheckWithoutTheIntegrityCheck(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	valid, zeroed := filepath.Join(dir, "valid.db"), filepath.Join(dir, "zeroed.db")
	copyDatabase(t, valid, "delete", 1)
	writeFiles(t, map[string]string{zeroed: strings.Repeat("\x00", 4096)})
	verdict := Check(ctx, valid, true, false, 0)
	if verdict.Valid != Good || !strings.Contains(verdict.Message, "starts with the SQLite header") {
		t.Fatalf("a database checked by its header answered %v, %q", verdict.Valid, verdict.Message)
	}
	if verdict := Check(ctx, zeroed, true, false, 0); verdict.Valid != Bad {
		t.Fatalf("a zeroed file checked by its header answered %v, %q", verdict.Valid, verdict.Message)
	}
	if verdict := Check(ctx, zeroed, false, false, 0); verdict.Valid != Good || !strings.Contains(verdict.Message, "large enough") {
		t.Fatalf("a zeroed file checked by its size alone answered %v, %q", verdict.Valid, verdict.Message)
	}
}

// A main file cut short, or whose header is damaged, is judged through the write-ahead log beside it: a log that holds every page makes it
// Good, a log that holds none leaves it Bad, and an empty main file is judged by its bytes alone and keeps its log, which SQLite would
// throw away at its first open
func TestCheckReadsThroughTheLog(t *testing.T) {
	ctx := t.Context()
	main, log := checkLogged(t, filepath.Join(t.TempDir(), "state.db"))
	damagedHeader := append([]byte(strings.Repeat("\x00", len(headerMagic))), main[len(headerMagic):]...)
	cases := []struct {
		name       string
		main, log  []byte
		want       Tri
		says, also string
	}{
		{"short main file", main[:50], log, Good, "read it through its write-ahead log", "integrity check of"},
		{"damaged header", damagedHeader, log, Good, "header of", "passed"},
		{"torn log", main[:50], []byte(strings.Repeat("\x01", 32)), Bad, "", ""},
		{"empty main file", nil, log, Bad, "is empty", ""},
	}
	for _, c := range cases {
		path := filepath.Join(t.TempDir(), "state.db")
		if err := os.WriteFile(path, c.main, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+"-wal", c.log, 0o600); err != nil {
			t.Fatal(err)
		}
		verdict := Check(ctx, path, true, true, 0)
		if verdict.Valid != c.want || !strings.Contains(verdict.Message, c.says) || !strings.Contains(verdict.Message, c.also) {
			t.Fatalf("%s: the verdict is %v with %q, and should be %v", c.name, verdict.Valid, verdict.Message, c.want)
		}
		if c.main == nil {
			if kept, err := os.ReadFile(path + "-wal"); err != nil || string(kept) != string(c.log) {
				t.Fatalf("%s: the check changed the log: %d bytes, %v", c.name, len(kept), err)
			}
		}
	}
}

// The limit is held to what SQLite reads through the log, not to the few bytes of a main file cut short: a log that serves more than the
// limit gets the read of the schema in place of the full integrity check (upstream
// test_short_main_file_served_by_a_large_wal_keeps_the_scan_limit)
func TestCheckOfAShortMainFileKeepsTheLimit(t *testing.T) {
	main, log := checkLogged(t, filepath.Join(t.TempDir(), "state.db"))
	path := filepath.Join(t.TempDir(), "state.db")
	writeFiles(t, map[string]string{path: string(main[:64]), path + "-wal": string(log)})
	verdict := Check(t.Context(), path, true, true, 4096)
	if verdict.Valid != Good || !strings.Contains(verdict.Message, "write-ahead log") ||
		!strings.Contains(verdict.Message, "in place of the full integrity check") {
		t.Fatalf("a main file of 64 bytes served by its log answered %v, %q", verdict.Valid, verdict.Message)
	}
}

// Verify passes a Good verdict, gives the reason of a Bad one, and says to try again for a file that could not be read at the moment
func TestVerifyWrapsTheVerdict(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	valid, zeroed := filepath.Join(dir, "valid.db"), filepath.Join(dir, "zeroed.db")
	copyDatabase(t, valid, "wal", 10)
	writeFiles(t, map[string]string{zeroed: strings.Repeat("\x00", 4096)})
	if err := Verify(ctx, valid, 0); err != nil {
		t.Fatalf("a whole database failed to verify: %v", err)
	}
	if err := Verify(ctx, zeroed, 0); err == nil || !strings.Contains(err.Error(), "is not a SQLite database") {
		t.Fatalf("a zeroed file answered %v", err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if verdict := Check(ended, valid, true, true, 0); verdict.Valid != Unknown {
		t.Fatalf("a check whose context ended answered %v, %q", verdict.Valid, verdict.Message)
	}
	if err := Verify(ended, valid, 0); err == nil || !strings.Contains(err.Error(), "try again") {
		t.Fatalf("a verify whose context ended answered %v", err)
	}
}
