package sessions

import (
	"strings"
	"testing"
	"unicode/utf8"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// FitTitle keeps a short title as SanitizeTitle keeps it and cuts a long one with "..." to MaxTitle less the room for a number, counting
// characters and not bytes, so the title with the largest number NextTitle gives still fits a session
func TestFitTitle(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"short", "Room: Plans", "Room: Plans"},
		{"spaced", "  Room:\tPlans \n next ", "Room: Plans next"},
		{"hidden characters", "Room:\x00 Pl​ans", "Room: Plans"},
		{"long", "Room: " + strings.Repeat("a", 200), "Room: " + strings.Repeat("a", MaxTitle-titleNumber-3-6) + "..."},
		{"wide", strings.Repeat("é", 150), strings.Repeat("é", MaxTitle-titleNumber-3) + "..."},
		{"cut at a space", strings.Repeat("ab ", 60), strings.TrimRight(strings.Repeat("ab ", 30), " ") + "..."},
	} {
		got := FitTitle(c.in)
		if got != c.want {
			t.Errorf("%s: FitTitle(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
		if n := utf8.RuneCountInString(got); n > MaxTitle-titleNumber {
			t.Errorf("%s: FitTitle gave %d characters, more than %d", c.name, n, MaxTitle-titleNumber)
		}
		if _, err := SanitizeTitle(got + " #999999"); err != nil {
			t.Errorf("%s: the fitted title with a number does not fit a session: %v", c.name, err)
		}
	}
}

// Labeled accepts the title and the title with the number NextTitle gives it, and nothing else
func TestLabeled(t *testing.T) {
	for _, c := range []struct {
		held, title string
		want        bool
	}{
		{"Room: Plans", "Room: Plans", true},
		{"Room: Plans #2", "Room: Plans", true},
		{"Room: Plans #12", "Room: Plans", true},
		{"Room: Plans #2", "Room: Plans #2", true},
		{"Room: Plans", "Room: Plans #2", false},
		{"Room: Roadmap", "Room: Plans", false},
		{"Room: Plans 2", "Room: Plans", false},
		{"Room: Plans #x", "Room: Plans", false},
		{"", "Room: Plans", false},
	} {
		if got := Labeled(&sessionsv1.Session{Title: c.held}, c.title); got != c.want {
			t.Errorf("Labeled(%q, %q) = %t, want %t", c.held, c.title, got, c.want)
		}
	}
}
