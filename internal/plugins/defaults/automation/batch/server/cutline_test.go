package server

import (
	"os"
	"path/filepath"
	"testing"
)

// Verify a row finished after a process died partway through writing a row line, and a trajectory written after one died partway
// through writing a batch file line, are each read on their own: the cut line is closed off, so a continued batch neither loses the row
// from its listing nor runs a finished prompt again.
func TestALineAfterACutLineIsKept(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, rowsFile), []byte(`{"index":0,"state":"done"}`+"\n"+`{"index":1,"sta`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendRow(dir, Row{Index: 2, State: rowDone}); err != nil {
		t.Fatal(err)
	}
	if rows := readRows(dir); len(rows) != 2 || rows[2].State != rowDone {
		t.Errorf("the rows after a cut row line read as %d rows with row 2 %q, want rows 0 and 2 with row 2 done", len(rows), rows[2].State)
	}

	batch := batchFile(dir, 0)
	if err := os.WriteFile(batch, []byte(`{"prompt_index":0,"conversations":[{"from":"hum`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendLine(batch, []byte(`{"prompt_index":1,"prompt":"Second prompt."}`)); err != nil {
		t.Fatal(err)
	}
	if done := completedPrompts(dir, func(string) {}); !done["Second prompt."] {
		t.Errorf("the prompts finished after a cut batch line read as %v, want the second prompt finished", done)
	}
}
