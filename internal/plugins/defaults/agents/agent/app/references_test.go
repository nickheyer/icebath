package app

import (
	"testing"

	referencesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/references/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// TestOffersShowWorkspaceTextSafely checks the completions the @ menu draws: a file name or a commit subject comes without escape
// sequences or control characters and on one line, a label with nothing left shows its text quoted, and the text that goes into the
// prompt is the text the server sent.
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
			t.Errorf("%v is offered as %q, want %q", c.offer, got, c.want)
		}
	}
}
