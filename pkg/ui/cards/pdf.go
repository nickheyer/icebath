package cards

import (
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// paged reports whether PDF page rendering is enabled and path has a .pdf extension.
func (c *Composer) paged(path string) bool {
	return c.Pages != nil && strings.EqualFold(filepath.Ext(path), ".pdf")
}

// PlaceImages inserts image labels for paths at the cursor as a single undoable edit, returning nil during history search.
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

// Place inserts text at the cursor as a single undoable edit, adding spaces around it when adjacent to non-whitespace.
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

// isSpace reports whether r is a space, tab, or newline character.
func isSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r'
}
