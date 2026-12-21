package meet

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Verify a line appended to a call file after a process died partway through appending one is read on its own: the cut line is
// closed off, so a speech item queued next is not joined to it, which would leave the item unsaid forever.
func TestALineAfterACutLineIsReadOnItsOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "say.jsonl")
	if err := os.WriteFile(path, []byte(`{"id":"one","text":"Hello."}`+"\n"+`{"id":"two","te`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendLine(path, `{"id":"three","text":"Goodbye."}`); err != nil {
		t.Fatal(err)
	}
	lines, err := readLines(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(lines, `{"id":"three","text":"Goodbye."}`) {
		t.Errorf("the lines of a call file around a cut line read as %q, want the appended line on its own", lines)
	}
}
