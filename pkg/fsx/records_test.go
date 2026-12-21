package fsx

import (
	"os"
	"path/filepath"
	"testing"
)

// Verify a record appended through OpenRecords is read on its own after a writer left the record before it cut, that a file ending
// with a whole record, an empty file and a missing one get nothing before the new record, and that the record end can be any byte.
func TestOpenRecordsClosesACutRecordBeforeTheNext(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name, before, after string
		end                 byte
	}{
		{"cut line", "{\"line\":1}\n{\"li", "{\"line\":1}\n{\"li\n{\"line\":2}\n", '\n'},
		{"whole line", "{\"line\":1}\n", "{\"line\":1}\n{\"line\":2}\n", '\n'},
		{"empty", "", "{\"line\":2}\n", '\n'},
		{"cut path", "/one\x00/tw", "/one\x00/tw\x00/three\x00", 0},
	}
	for _, c := range cases {
		path := filepath.Join(dir, c.name)
		if err := os.WriteFile(path, []byte(c.before), 0o600); err != nil {
			t.Fatal(err)
		}
		record := "{\"line\":2}\n"
		if c.end == 0 {
			record = "/three\x00"
		}
		f, err := OpenRecords(path, 0o600, c.end)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(record); err != nil {
			t.Fatal(err)
		}
		f.Close()
		if got, _ := os.ReadFile(path); string(got) != c.after {
			t.Errorf("%s: appending a record left %q, want %q", c.name, got, c.after)
		}
	}
	missing := filepath.Join(dir, "missing")
	f, err := OpenRecords(missing, 0o640, '\n')
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("{}\n")
	f.Close()
	if info, err := os.Stat(missing); err != nil || info.Mode().Perm()&^0o640 != 0 {
		t.Errorf("a missing file was made with %v (%v), want at most mode %v", info.Mode(), err, os.FileMode(0o640))
	}
	if got, _ := os.ReadFile(missing); string(got) != "{}\n" {
		t.Errorf("a missing file holds %q after one record, want only the record", got)
	}
}
