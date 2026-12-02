package cards

import (
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// Whether a dropped file is a PDF the app takes as its pages, by its name
func (c *Composer) paged(path string) bool {
	return c.Pages != nil && strings.EqualFold(filepath.Ext(path), ".pdf")
}

// Puts the labels of the files at the cursor as one edit, apart from the words around it, each attaching its image as the line is sent,
// as a drop puts in the image it attaches; the prompt left alone while a search of its history runs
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

// Puts the text at the cursor as one edit, apart from the words around it, so undo takes it back; a reference it writes is read as one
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

// Whether a character keeps what comes beside it apart
func isSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r'
}
