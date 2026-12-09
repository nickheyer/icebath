package mail

import (
	"testing"
)

// The file of the bots in a folder whose name holds ?, # or an escape, or a copy a backup holds there, is inspected and tallied where it
// is, read only
func TestInspectAndTallyReadAFileInAFolderOfAnyName(t *testing.T) {
	s, _ := oddStore(t)
	if problem := Inspect(t.Context(), s.Path()); problem != "" {
		t.Fatalf("Inspect of the file of the bots at %s found %q", s.Path(), problem)
	}
	n, err := Tally(t.Context(), s.Path())
	if err != nil || n != 0 {
		t.Fatalf("Tally of the file of the bots at %s = %d, %v; want no deliveries", s.Path(), n, err)
	}
}
