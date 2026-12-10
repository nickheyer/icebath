package cards

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// AttachedChip identifies an attached-file chip whose path and media type are stored out of band.
const AttachedChip = "attached"

// chipsOf returns the paste chips referenced in text followed by chips for the attached files.
func (c *Composer) chipsOf(text string, files []attachment) []Chip {
	chips := c.pastesIn(text)
	for _, file := range files {
		chips = append(chips, Chip{Kind: AttachedChip, Path: file.Path, Mime: file.Media})
	}
	return chips
}

// attachedPaths returns the file paths of all attached-file chips in order.
func attachedPaths(chips []Chip) []string {
	var paths []string
	for _, chip := range chips {
		if chip.Kind == AttachedChip && chip.Path != "" {
			paths = append(paths, chip.Path)
		}
	}
	return paths
}

// recalled restores paste chips and attached file metadata from a history or draft entry, and reads file bytes asynchronously.
func (c *Composer) recalled(e Entry) tea.Cmd {
	c.retake(e.Chips)
	c.attachments = nil
	for _, chip := range e.Chips {
		if chip.Kind == AttachedChip && chip.Path != "" {
			c.attachments = append(c.attachments, attachment{Path: chip.Path, Media: chip.Mime})
		}
	}
	return c.reread()
}

// reread asynchronously reads bytes for attached files missing data, dropping unreadable files and notifying the user.
func (c *Composer) reread() tea.Cmd {
	var paths []string
	for _, file := range c.attachments {
		if file.Data == nil {
			paths = append(paths, file.Path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	return func() tea.Msg {
		read := map[string][]byte{}
		failed := map[string]error{}
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				failed[path] = readFailure(err)
				continue
			}
			read[path] = data
		}
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			var notes []string
			c.attachments = slices.DeleteFunc(c.attachments, func(file attachment) bool {
				if file.Data != nil {
					return false
				}
				if err, ok := failed[file.Path]; ok {
					notes = append(notes, lang.T("%s was not attached. %s", filepath.Base(file.Path), lang.Error(err)))
					return true
				}
				return false
			})
			for i, file := range c.attachments {
				if data, ok := read[file.Path]; ok && file.Data == nil {
					c.attachments[i].Data = data
				}
			}
			if len(notes) == 0 {
				return nil
			}
			return wm.Notify(strings.Join(notes, " "), wm.Warn)
		}}
	}
}

// loaded ensures all attachments have byte data, reading missing files from disk and collecting errors for unreadable ones.
func loaded(files []Attachment) ([]Attachment, []string) {
	var out []Attachment
	var notes []string
	for _, file := range files {
		if file.Data == nil {
			data, err := os.ReadFile(file.Path)
			if err != nil {
				notes = append(notes, lang.T("%s was not attached. %s", filepath.Base(file.Path), lang.Error(readFailure(err))))
				continue
			}
			file.Data = data
		}
		out = append(out, file)
	}
	return out, notes
}
