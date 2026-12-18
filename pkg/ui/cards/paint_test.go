package cards

import (
	"strings"
	"testing"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Verifies the margin padding strings are as wide as the margins they pad.
func TestMarginPaddingIsAsWideAsTheMargins(t *testing.T) {
	if strings.Repeat(" ", space.Lead) != leadPad || strings.Repeat(" ", litEdge) != edgePad {
		t.Errorf("leadPad = %q and edgePad = %q, want %d and %d spaces", leadPad, edgePad, space.Lead, litEdge)
	}
}

// paintedRow returns the trimmed text content of row y in buf.
func paintedRow(buf *uv.Buffer, y int) string {
	var row strings.Builder
	for x := 0; x < buf.Width(); x++ {
		if c := buf.CellAt(x, y); c != nil && c.Content != "" {
			row.WriteString(c.Content)
		}
	}
	return strings.TrimRight(row.String(), " ")
}

// Verify standalone CR characters are stripped instead of overwriting earlier characters on the row.
func TestStyledTextNeverWritesOverItself(t *testing.T) {
	buf := uv.NewBuffer(20, 2)
	NewPainter(buf, theme.Plain()).Styled(0, 0, 20, 2, "saved\rXX\r\nnext")
	if got := paintedRow(buf, 0); got != "savedXX" {
		t.Errorf("row 0 = %q, want %q", got, "savedXX")
	}
	if got := paintedRow(buf, 1); got != "next" {
		t.Errorf("row 1 = %q, want %q", got, "next")
	}
	for text, want := range map[string]string{"plain": "plain", "a\rb": "ab", "a\r\nb": "a\nb", "\r\r": ""} {
		if got := unreturned(text); got != want {
			t.Errorf("unreturned(%q) = %q, want %q", text, got, want)
		}
	}
}

// Verify zero-width control characters do not advance buffer columns.
func TestPlainTextGivesNoColumnToACharacterWithoutWidth(t *testing.T) {
	buf := uv.NewBuffer(20, 1)
	th := theme.Plain()
	if n := NewPainter(buf, th).Text(0, 0, "ab\x07cd\x00", th.Text, false); n != 4 {
		t.Errorf("Text() used %d cells, want 4", n)
	}
	if got := paintedRow(buf, 0); got != "abcd" {
		t.Errorf("row 0 = %q, want %q", got, "abcd")
	}
}
