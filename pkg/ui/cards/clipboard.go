package cards

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/clipimage"
	"github.com/nickheyer/icebath/v2/pkg/pasted"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// clips returns the folder under Pasted where clipboard images are saved, and under pasted.Fallback when Pasted is empty.
func (c *Composer) clips() string {
	base := c.Pasted
	if base == "" {
		base = pasted.Fallback()
	}
	return filepath.Join(base, "clipboard")
}

// PasteImage attaches the clipboard image to the message being written, for /paste and its key. The image is read off the UI loop within
// its time limit, saved as a file under Pasted, and put at the cursor as its label in one edit that undo takes back. Sending reads the
// label to attach the image. When the image cannot be read, the user sees why, with the full install instructions for a missing program
// the first time
func (c *Composer) PasteImage() tea.Cmd {
	return c.clipboardImage(false)
}

// clipboardImage reads the clipboard image and puts it in like PasteImage. With quiet set, a failed read stays silent, because many
// terminals paste nothing at all for an image on the clipboard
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

// unpasted returns the notice for a clipboard image that was not attached. It gives the program to install, or says why no desktop
// clipboard is reachable, in full the first time and in short after that. A quiet read returns nil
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
	return wm.Notify(lang.T("Could not attach the clipboard image. %s", strs.Full(lang.Error(err))), wm.Warn)
}

// pastedImage handles a paste that is an image rather than text. A paste of nothing but line breaks, which many terminals send for an
// image on the clipboard, reads the clipboard image quietly. An image pasted as a data URL is saved and put in as its label. It returns
// false when the paste is text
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
				return wm.Notify(lang.T("Could not attach the pasted image. %s", strs.Full(lang.Error(err))), wm.Warn)
			}
			return c.placeImage(path, img, true)
		}}
	}, true
}

// pastedText reports whether the paste put usable text into the prompt, compared with the prompt before it. Empty text, or the noise
// an image leaves when read as text, is not usable
func (c *Composer) pastedText(before composerSnap) bool {
	start, end := inserted(before.value, c.ta.Value())
	return clipimage.Usable(string([]rune(c.ta.Value())[start:end]))
}

// placeImage puts the label for the saved image at the cursor in one edit, apart from the words around it (pdf.go), and says what was
// attached and how to undo it. dataURL marks an image the terminal pasted as a data URL, and an image read from the clipboard leaves it
// unset
func (c *Composer) placeImage(path string, img clipimage.Image, dataURL bool) tea.Cmd {
	placed := c.Place(labelOf(path))
	said := lang.Window()
	width, height, size := said.Number(img.Width), said.Number(img.Height), said.Size(float64(len(img.PNG)))
	words := lang.T("Attached clipboard image (%s × %s pixels, %s).", width, height, size)
	if dataURL {
		words = lang.T("Attached pasted image (%s × %s pixels, %s).", width, height, size)
	}
	if undo := c.keys.Display("text.undo"); undo != "" {
		words += " " + lang.T("Press %s to undo.", undo)
	}
	return tea.Batch(wm.Notify(words, wm.Success), placed)
}
