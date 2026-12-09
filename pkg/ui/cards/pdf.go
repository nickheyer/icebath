package cards

import (
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// paged reports whether the app turns PDFs into pages and the dropped file at path has a .pdf extension
func (c *Composer) paged(path string) bool {
	return c.Pages != nil && strings.EqualFold(filepath.Ext(path), ".pdf")
}

// PlaceImages puts a label for each file in paths at the cursor in one edit, with a space between the labels and the surrounding words.
// Sending the line attaches the image for each label, the same way a file drop attaches its image. It leaves the prompt unchanged while
// a history search runs
func (c *Composer) PlaceImages(paths []string) tea.Cmd {
	if len(paths) == 0 || c.search != nil {
		return nil
	}
	labels := make([]string, len(paths))
	for i, path := range paths {
		labels[i] = labelOf(path)
	}
	return c.Place(strings.Join(labels, " "))
}

// Place puts text at the cursor in one edit that undo takes back. It adds a space on either side where text would touch other characters,
// so a reference that Place writes stays a separate word
func (c *Composer) Place(text string) tea.Cmd {
	if text == "" || c.search != nil {
		return nil
	}
	before := c.snap()
	runes := []rune(before.value)
	at := min(before.cursor, len(runes))
	if at > 0 && !isSpace(runes[at-1]) {
		text = " " + text
	}
	if at < len(runes) && !isSpace(runes[at]) {
		text += " "
	}
	c.restore(composerSnap{value: string(runes[:at]) + text + string(runes[at:]), cursor: at + len([]rune(text))})
	c.tracked(before)
	c.follow()
	return c.persist()
}

// isSpace reports whether r is a space, tab or line break, which keeps the characters on each side apart
func isSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r'
}
