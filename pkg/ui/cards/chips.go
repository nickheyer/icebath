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

// Kind of the chip of a file attached to the prompt beside its text, kept by its path and type, which no label stands for
const AttachedChip = "attached"

// Chips of a prompt as the history and its draft keep it: the pastes whose labels the text shows, then the files attached to it
func (c *Composer) chipsOf(text string, files []attachment) []Chip {
	chips := c.pastesIn(text)
	for _, file := range files {
		chips = append(chips, Chip{Kind: AttachedChip, Path: file.Path, Mime: file.Media})
	}
	return chips
}

// Paths of the files the chips keep attached, in order
func attachedPaths(chips []Chip) []string {
	var paths []string
	for _, chip := range chips {
		if chip.Kind == AttachedChip && chip.Path != "" {
			paths = append(paths, chip.Path)
		}
	}
	return paths
}

// Takes back the chips of an entry put back into the prompt from the history or a kept draft: its pastes into the prompt's own, and the
// files it kept attached in place of the prompt's, by path and type at once so a message sent right away takes them, their bytes read
// again off the UI loop by the command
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

// Reads off the UI loop the bytes of the attached files that have none yet, each taken in once read while the prompt still holds it; a
// file that can't be read any more is let go of and said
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

// The files a message takes with their bytes, those not read yet read now, off the UI loop as a message is sent; each that can't be read
// is left out and said in a note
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
