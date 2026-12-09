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

// AttachedChip is the chip kind for a file attached beside the prompt text. The chip keeps the file path and media type, and no label in the
// text refers to it
const AttachedChip = "attached"

// chipsOf returns the chips that the history and the drafts keep for a prompt: the paste chips with a label in text, then a chip for each
// attached file
func (c *Composer) chipsOf(text string, files []attachment) []Chip {
	chips := c.pastesIn(text)
	for _, file := range files {
		chips = append(chips, Chip{Kind: AttachedChip, Path: file.Path, Mime: file.Media})
	}
	return chips
}

// attachedPaths returns the paths for the attached file chips, in order
func attachedPaths(chips []Chip) []string {
	var paths []string
	for _, chip := range chips {
		if chip.Kind == AttachedChip && chip.Path != "" {
			paths = append(paths, chip.Path)
		}
	}
	return paths
}

// recalled restores the chips for an entry that the user brings back into the prompt from the history or a kept draft. The entry paste
// chips join the prompt paste chips, and the entry files replace the prompt attachments right away by path and type, so a message sent at
// once still takes them. The returned command reads the file bytes again off the UI loop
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

// reread reads the bytes for the attached files that have no data, off the UI loop. Each file takes its bytes after the read if the prompt
// still has that file. A file that can no longer be read is dropped from the attachments, and a warning shows the file name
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

// loaded returns the files for a message with their bytes, and reads any unread file now, off the UI loop while the message is sent. A
// file that can't be read is left out, and a note explains why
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
