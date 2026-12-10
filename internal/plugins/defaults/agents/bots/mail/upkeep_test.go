package mail

import (
	"testing"
)

// Verify that Inspect and Tally work read-only on databases in paths with URI-special characters.
func TestInspectAndTallyReadAFileInAFolderOfAnyName(t *testing.T) {
	s, _ := oddStore(t)
	if problem := Inspect(t.Context(), s.Path()); problem != "" {
		t.Fatalf("Inspect(%s) returned %q", s.Path(), problem)
	}
	n, err := Tally(t.Context(), s.Path())
	if err != nil || n != 0 {
		t.Fatalf("Tally(%s) = %d, %v; want 0", s.Path(), n, err)
	}
}
