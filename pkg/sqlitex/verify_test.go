package sqlitex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// checkDamaged creates a database at path and corrupts a table leaf page in the second half of the file to simulate a torn write.
func checkDamaged(t *testing.T, path string) {
	t.Helper()
	copyDatabase(t, path, "delete", 3000)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	size := int(ParseHeader(data).PageSize)
	if size == 0 {
		t.Fatalf("%s has zero page size in header", path)
	}
	for at := len(data) / size / 2; at < len(data)/size; at++ {
		page := data[at*size : (at+1)*size]
		// SQLite table leaf B-tree pages start with page type 13.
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
	t.Fatalf("%s has no table leaf page in its second half", path)
}

// checkLogged creates a WAL database at path with uncheckpointed rows and returns the raw main and WAL file bytes before close.
func checkLogged(t *testing.T, path string) ([]byte, []byte) {
	t.Helper()
	conn, release := walDatabase(t, path)
	defer release()
	// Checkpoint row 1 to the main file and keep subsequent writes (including page 1 updates) in the WAL.
	walExec(t, conn, "PRAGMA wal_checkpoint(TRUNCATE)")
	walExec(t, conn, "PRAGMA wal_autocheckpoint=0")
	walExec(t, conn, "WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i + 1 FROM n WHERE i < 2000) INSERT INTO rows SELECT i FROM n")
	main, err := os.ReadFile(path)
	if err != nil || len(main) < leastPage {
		t.Fatalf("main file %s length = %d (err=%v); expected >= %d", path, len(main), err, leastPage)
	}
	log, err := os.ReadFile(path + "-wal")
	if err != nil || len(log) == 0 {
		t.Fatalf("WAL %s length = %d (err=%v); expected > 0", path, len(log), err)
	}
	return main, log
}

// TestCheckVerdicts verifies Check outcomes, messages, and file sizes across valid, corrupt, empty, missing, and oversized inputs.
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
		{"valid", valid, 0, Good, "Integrity check for"},
		{"valid with WAL", logged, 0, Good, "passed"},
		{"valid over limit", valid, 1, Good, "verified schema instead of full integrity check"},
		{"missing", at("missing.db"), 0, Bad, "File does not exist at"},
		{"short", at("short.db"), 0, Bad, "is 36 bytes, below the SQLite minimum"},
		{"tiny", at("tiny.db"), 0, Bad, "is 6 bytes, below the SQLite minimum"},
		{"empty", at("empty.db"), 0, Bad, "is empty"},
		{"zeroed", at("zeroed.db"), 0, Bad, "is not a SQLite database (starts with " + strings.Repeat("00", 16)},
		{"garbage", at("garbage.db"), 0, Bad, "is not a SQLite database (starts with " + strings.Repeat("01", 16)},
		{"zeroed over limit", at("zeroed.db"), 1, Bad, "is not a SQLite database"},
		{"header only", at("header.db"), 0, Bad, "SQLite cannot open"},
		{"header only over limit", at("header.db"), 1, Bad, "could not be read"},
		{"damaged leaf", damaged, 0, Bad, damaged},
		{"damaged leaf over limit", damaged, 200, Good, "instead of full integrity check"},
		{"directory", folder, 0, Bad, "is not a regular file"},
	}
	for _, c := range cases {
		verdict := Check(ctx, c.path, true, true, c.limit)
		if verdict.Valid != c.want || !strings.Contains(verdict.Message, c.says) {
			t.Fatalf("%s: Check = (%v, %q); expected (%v, containing %q)", c.name, verdict.Valid, verdict.Message, c.want, c.says)
		}
		info, err := os.Stat(c.path)
		switch {
		case err != nil && verdict.Sized:
			t.Fatalf("%s: missing file reported Sized=true, Size=%d", c.name, verdict.Size)
		case err == nil && (!verdict.Sized || verdict.Size != info.Size()):
			t.Fatalf("%s: size = (%d, %v); expected (%d, true)", c.name, verdict.Size, verdict.Sized, info.Size())
		}
	}
}

// TestCheckWithoutTheIntegrityCheck verifies header-only and size-only Check modes when pragma is false.
func TestCheckWithoutTheIntegrityCheck(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	valid, zeroed := filepath.Join(dir, "valid.db"), filepath.Join(dir, "zeroed.db")
	copyDatabase(t, valid, "delete", 1)
	writeFiles(t, map[string]string{zeroed: strings.Repeat("\x00", 4096)})
	verdict := Check(ctx, valid, true, false, 0)
	if verdict.Valid != Good || !strings.Contains(verdict.Message, "valid SQLite header") {
		t.Fatalf("header check = (%v, %q); expected Good", verdict.Valid, verdict.Message)
	}
	if verdict := Check(ctx, zeroed, true, false, 0); verdict.Valid != Bad {
		t.Fatalf("header check on zeroed file = (%v, %q); expected Bad", verdict.Valid, verdict.Message)
	}
	if verdict := Check(ctx, zeroed, false, false, 0); verdict.Valid != Good || !strings.Contains(verdict.Message, "minimum SQLite file size") {
		t.Fatalf("size-only check on zeroed file = (%v, %q); expected Good", verdict.Valid, verdict.Message)
	}
}

// TestCheckReadsThroughTheLog verifies Check evaluates truncated or header-damaged non-empty files through their WAL, while rejecting empty main files without touching the WAL.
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
		{"short main file", main[:50], log, Good, "reading via write-ahead log", "Integrity check for"},
		{"damaged header", damagedHeader, log, Good, "is damaged", "passed"},
		{"corrupt log", main[:50], []byte(strings.Repeat("\x01", 32)), Bad, "", ""},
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
			t.Fatalf("%s: Check = (%v, %q); expected %v", c.name, verdict.Valid, verdict.Message, c.want)
		}
		if c.main == nil {
			if kept, err := os.ReadFile(path + "-wal"); err != nil || string(kept) != string(c.log) {
				t.Fatalf("%s: WAL was modified (%d bytes, err=%v)", c.name, len(kept), err)
			}
		}
	}
}

// TestCheckOfAShortMainFileKeepsTheLimit verifies Check applies limit against the effective WAL-recovered size rather than a truncated main file size.
func TestCheckOfAShortMainFileKeepsTheLimit(t *testing.T) {
	main, log := checkLogged(t, filepath.Join(t.TempDir(), "state.db"))
	path := filepath.Join(t.TempDir(), "state.db")
	writeFiles(t, map[string]string{path: string(main[:64]), path + "-wal": string(log)})
	verdict := Check(t.Context(), path, true, true, 4096)
	if verdict.Valid != Good || !strings.Contains(verdict.Message, "write-ahead log") ||
		!strings.Contains(verdict.Message, "instead of full integrity check") {
		t.Fatalf("Check on 64-byte main file with WAL = (%v, %q); expected Good schema check", verdict.Valid, verdict.Message)
	}
}

// TestVerifyWrapsTheVerdict verifies Verify returns nil for Good, the check message for Bad, and a retryable error for Unknown.
func TestVerifyWrapsTheVerdict(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	valid, zeroed := filepath.Join(dir, "valid.db"), filepath.Join(dir, "zeroed.db")
	copyDatabase(t, valid, "wal", 10)
	writeFiles(t, map[string]string{zeroed: strings.Repeat("\x00", 4096)})
	if err := Verify(ctx, valid, 0); err != nil {
		t.Fatalf("Verify(valid) failed: %v", err)
	}
	if err := Verify(ctx, zeroed, 0); err == nil || !strings.Contains(err.Error(), "is not a SQLite database") {
		t.Fatalf("Verify(zeroed) = %v", err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if verdict := Check(ended, valid, true, true, 0); verdict.Valid != Unknown {
		t.Fatalf("Check(canceled) = (%v, %q); expected Unknown", verdict.Valid, verdict.Message)
	}
	if err := Verify(ended, valid, 0); err == nil || !strings.Contains(err.Error(), "try again") {
		t.Fatalf("Verify(canceled) = %v", err)
	}
}
