package app

import (
	"testing"

	referencesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/references/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// TestOffersShowWorkspaceTextSafely verifies that completion labels strip control characters and fall back to quoted ASCII when empty.
func TestOffersShowWorkspaceTextSafely(t *testing.T) {
	for _, c := range []struct {
		offer *referencesv1.Offer
		want  cards.Offer
	}{
		{&referencesv1.Offer{Text: "@file:notes.md", Meta: "1 KB"},
			cards.Offer{Text: "@file:notes.md", Display: "@file:notes.md", Meta: "1 KB"}},
		{&referencesv1.Offer{Text: "@commit:abc123", Display: "abc123 fix\x1b]0;pwned\x07 the\nparser\x07",
			Meta: "\x1b[31mtwo\rdays\u009b2J ago"},
			cards.Offer{Text: "@commit:abc123", Display: "abc123 fix the parser", Meta: "two days ago"}},
		{&referencesv1.Offer{Text: "@file:\x1b[2J", Display: "\x1b[2J\x07"}, cards.Offer{Text: "@file:\x1b[2J", Display: `"\x1b[2J\a"`}},
		{&referencesv1.Offer{}, cards.Offer{}},
	} {
		if got := offered(c.offer); got != c.want {
			t.Errorf("offered(%v) = %q, want %q", c.offer, got, c.want)
		}
	}
}
