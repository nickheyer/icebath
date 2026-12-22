package languages

import (
	"slices"
	"testing"
)

// TestTheEnvironmentNamesTheUsersLanguagesInOrder verifies that environments lists LC_ALL, LC_MESSAGES, each entry of LANGUAGE and
// LANG in that order, leaving out empty entries, C and POSIX, and that environment is the first of them.
func TestTheEnvironmentNamesTheUsersLanguagesInOrder(t *testing.T) {
	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "C.UTF-8")
	t.Setenv("LANGUAGE", "de_AT:fr: :POSIX")
	t.Setenv("LANG", "pt_BR.UTF-8")
	if got := environments(); !slices.Equal(got, []string{"de_AT", "fr", "pt_BR.UTF-8"}) {
		t.Errorf("environments() = %q", got)
	}
	if got := environment(); got != "de_AT" {
		t.Errorf("environment() = %q, want de_AT", got)
	}
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "C")
	if got := environments(); len(got) != 0 {
		t.Errorf("environments() with only C set = %q, want none", got)
	}
	if got := environment(); got != "" {
		t.Errorf("environment() with only C set = %q, want empty", got)
	}
}
