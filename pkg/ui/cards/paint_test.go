package cards

import (
	"strings"
	"testing"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// paintedRow returns the words on one row of a buffer a card painted, without the blanks after them
func paintedRow(buf *uv.Buffer, y int) string {
	var row strings.Builder
	for x := 0; x < buf.Width(); x++ {
		if c := buf.CellAt(x, y); c != nil && c.Content != "" {
			row.WriteString(c.Content)
		}
	}
	return strings.TrimRight(row.String(), " ")
}

// Text a card draws into its own buffer never writes over itself: a carriage return standing alone is dropped, so the words after it
// follow the words before it, and a carriage return before a line feed is the line break it was
func TestStyledTextNeverWritesOverItself(t *testing.T) {
	buf := uv.NewBuffer(20, 2)
	NewPainter(buf, theme.Plain()).Styled(0, 0, 20, 2, "saved\rXX\r\nnext")
	if got := paintedRow(buf, 0); got != "savedXX" {
		t.Errorf("the first row reads %q, want the words in the order they were given", got)
	}
	if got := paintedRow(buf, 1); got != "next" {
		t.Errorf("the second row reads %q, want the line after the break", got)
	}
	for text, want := range map[string]string{"plain": "plain", "a\rb": "ab", "a\r\nb": "a\nb", "\r\r": ""} {
		if got := unreturned(text); got != want {
			t.Errorf("unreturned(%q) = %q, want %q", text, got, want)
		}
	}
}

// A character that takes no cell on its own holds no column in plain text a card draws: the words on both sides of it stand side by side
// and the count of cells is the count of the words' cells
func TestPlainTextGivesNoColumnToACharacterWithoutWidth(t *testing.T) {
	buf := uv.NewBuffer(20, 1)
	th := theme.Plain()
	if n := NewPainter(buf, th).Text(0, 0, "ab\x07cd\x00", th.Text, false); n != 4 {
		t.Errorf("the text took %d cells, want 4", n)
	}
	if got := paintedRow(buf, 0); got != "abcd" {
		t.Errorf("the row reads %q, want the words side by side", got)
	}
}
