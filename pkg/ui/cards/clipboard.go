package cards

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/clipimage"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// clips returns the folder under Pasted where clipboard images are saved.
func (c *Composer) clips() string {
	base := c.Pasted
	if base == "" {
		base = PastedFallback()
	}
	return filepath.Join(base, "clipboard")
}

// PastedFallback returns the folder in the temporary folder where a composer with an empty Pasted saves clipboard images.
func PastedFallback() string {
	return filepath.Join(os.TempDir(), "icebath-attached")
}

// Attaches the image on the clipboard to the message being written, as /paste and its key do: read off the UI loop within its limit, kept
// as a file under Pasted, and put at the cursor as its label in one edit, which undo takes back and which item 75's sending reads. What
// keeps it from being read is said in words, the program to install in full the first time
func (c *Composer) PasteImage() tea.Cmd {
	return c.clipboardImage(false)
}

// The clipboard image read and put in as PasteImage does, quiet when nothing came of it, as for a paste of nothing, which is what many
// terminals paste for an image
func (c *Composer) clipboardImage(quiet bool) tea.Cmd {
	revision, dir := c.revision, c.clips()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), clipimage.Limit)
		defer cancel()
		sys := clipimage.Here()
		img, err := clipimage.Read(ctx, sys, clipimage.Run)
		// Where no program found an image, what keeps this computer from reading one says why
		if errors.Is(err, clipimage.ErrNone) {
			if blocker := clipimage.Blocker(sys, clipimage.Installed); blocker != nil {
				err = blocker
			}
		}
		path := ""
		if err == nil {
			path, err = clipimage.Keep(dir, img)
		}
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			if c.revision != revision || c.search != nil {
				return nil
			}
			if err != nil {
				return c.unpasted(err, quiet)
			}
			return c.placeImage(path, img, false)
		}}
	}
}

// What the user is told of a clipboard image that was not attached: the program to install, or why no desktop clipboard is reachable,
// in full the first time and in short after it. Nothing for a quiet read
func (c *Composer) unpasted(err error, quiet bool) tea.Cmd {
	if quiet {
		return nil
	}
	missing, lacks := errors.AsType[*clipimage.Missing](err)
	_, unreachable := errors.AsType[*clipimage.Unreachable](err)
	switch {
	case lacks && c.warned:
		return wm.Notify(lang.Error(missing), wm.Info)
	case unreachable && c.warned:
		return wm.Notify(lang.T("The desktop clipboard is unavailable."), wm.Info)
	case lacks:
		c.warned = true
		return wm.Notify(lang.Error(missing)+" "+missing.Remedy(), wm.Warn)
	case unreachable:
		c.warned = true
		return wm.Notify(lang.Error(err), wm.Warn)
	case errors.Is(err, clipimage.ErrNone):
		return wm.Notify(lang.Error(err), wm.Info)
	}
	return wm.Notify(lang.T("The clipboard image was not attached. %s", strs.Full(lang.Error(err))), wm.Warn)
}

// Takes a paste that is an image rather than text: one of nothing, as a terminal pastes for an image on the clipboard, which reads the
// clipboard image quietly, and an image a terminal pasted as a data URL, kept and put in as its label. false for a paste of text
func (c *Composer) pastedImage(msg tea.PasteMsg) (tea.Cmd, bool) {
	content := msg.Content
	switch {
	case strings.Trim(content, "\r\n") == "":
		return c.clipboardImage(true), true
	case !clipimage.DataURL(content):
		return nil, false
	}
	revision, dir := c.revision, c.clips()
	return func() tea.Msg {
		img, err := clipimage.FromDataURL(content)
		path := ""
		if err == nil {
			path, err = clipimage.Keep(dir, img)
		}
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			if c.revision != revision || c.search != nil {
				return nil
			}
			if err != nil {
				return wm.Notify(lang.T("The pasted image was not attached. %s", strs.Full(lang.Error(err))), wm.Warn)
			}
			return c.placeImage(path, img, true)
		}}
	}, true
}

// Whether what a paste put in since the prompt stood as before is text a person meant, rather than nothing or what an image read as text
// leaves
func (c *Composer) pastedText(before composerSnap) bool {
	start, end := inserted(before.value, c.ta.Value())
	return clipimage.Usable(string([]rune(c.ta.Value())[start:end]))
}

// Puts the label of the kept image at the cursor as one edit, apart from the words around it (pdf.go), and says what was attached and how
// undo takes it back. Pasted for an image a terminal pasted, otherwise the one read from the clipboard
func (c *Composer) placeImage(path string, img clipimage.Image, pasted bool) tea.Cmd {
	placed := c.Place(labelOf(path))
	said := lang.Window()
	width, height, size := said.Number(img.Width), said.Number(img.Height), said.Size(float64(len(img.PNG)))
	words := lang.T("Attached the clipboard image, %s by %s pixels, %s.", width, height, size)
	if pasted {
		words = lang.T("Attached the pasted image, %s by %s pixels, %s.", width, height, size)
	}
	if undo := c.keys.Display("text.undo"); undo != "" {
		words += " " + lang.T("%s takes it back.", undo)
	}
	return tea.Batch(wm.Notify(words, wm.Success), placed)
}
