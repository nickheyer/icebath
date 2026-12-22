package mail

import (
	"fmt"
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

// Verify that a removed bot is found by handle or profile in any case, follows a profile rename, is forgotten when the profile is a bot
// again or is deleted, and that the store keeps at most maxUnlisted records.
func TestARemovedBotIsRememberedUntilItComesBackOrItsProfileGoes(t *testing.T) {
	s := chainStore(t)
	ctx := t.Context()
	if err := s.Unlist(ctx, "helper", "Helpy"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"@HELPY", "helpy", "Helper"} {
		if found, ok, err := s.Unlisted(ctx, name); err != nil || !ok || found.Profile != "helper" || found.Handle != "helpy" ||
			found.Removed.IsZero() {
			t.Fatalf("Unlisted(%q) = %+v, %t, %v; want the helper record", name, found, ok, err)
		}
	}
	if _, err := s.Rekey(ctx, "helper", "aide"); err != nil {
		t.Fatal(err)
	}
	if found, ok, err := s.Unlisted(ctx, "helpy"); err != nil || !ok || found.Profile != "aide" {
		t.Fatalf("Unlisted after a rename = %+v, %t, %v; want profile aide", found, ok, err)
	}
	if err := s.Relist(ctx, "aide"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Unlisted(ctx, "helpy"); err != nil || ok {
		t.Fatalf("Unlisted after Relist = %t, %v; want the record gone", ok, err)
	}
	if err := s.Unlist(ctx, "aide", "helpy"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Drop(ctx, "aide"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Unlisted(ctx, "aide"); err != nil || ok {
		t.Fatalf("Unlisted after Drop = %t, %v; want the record gone", ok, err)
	}
	for i := range maxUnlisted + 3 {
		if err := s.Unlist(ctx, fmt.Sprintf("p%d", i), fmt.Sprintf("h%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	kept := 0
	for i := range maxUnlisted + 3 {
		if _, ok, err := s.Unlisted(ctx, fmt.Sprintf("p%d", i)); err != nil {
			t.Fatal(err)
		} else if ok {
			kept++
		}
	}
	if kept != maxUnlisted {
		t.Fatalf("records kept: want %d, got %d", maxUnlisted, kept)
	}
}
