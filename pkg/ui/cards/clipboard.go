package cards

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/clipimage"
	"github.com/nickheyer/icebath/v2/pkg/pasted"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// probeLimit bounds the quick check for an image after reading one failed.
const probeLimit = 10 * time.Second

// clips returns the directory under Pasted (or pasted.Fallback) where clipboard images are saved.
func (c *Composer) clips() string {
	base := c.Pasted
	if base == "" {
		base = pasted.Fallback()
	}
	return filepath.Join(base, "clipboard")
}

// PasteImage reads a clipboard image asynchronously, saves it under Pasted, and inserts its label at the cursor as a single undoable edit.
func (c *Composer) PasteImage() tea.Cmd {
	return c.clipboardImage(false)
}

// clipboardImage reads the clipboard image asynchronously. When quiet is true, read failures are suppressed.
func (c *Composer) clipboardImage(quiet bool) tea.Cmd {
	revision, dir := c.revision, c.clips()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), clipimage.Limit)
		defer cancel()
		sys := clipimage.Here()
		img, err := clipimage.Read(ctx, sys, clipimage.Run)
		// Explain why no clipboard image could be read when a tool or environment blocker exists, and tell an image that could not
		// be extracted apart from an empty clipboard.
		if errors.Is(err, clipimage.ErrNone) {
			if blocker := clipimage.Blocker(sys, clipimage.Installed); blocker != nil {
				err = blocker
			} else if imageHeld(sys) {
				err = clipimage.ErrUnread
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

// imageHeld reports whether the clipboard holds an image, asking for at most probeLimit.
func imageHeld(sys clipimage.System) bool {
	ctx, cancel := context.WithTimeout(context.Background(), probeLimit)
	defer cancel()
	return clipimage.Has(ctx, sys, clipimage.Run)
}

// unpasted returns a notification command explaining why a clipboard image could not be attached.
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

// pastedImage handles pasted image data URLs or blank newline pastes (which some terminals send for clipboard images), returning false for text.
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

// pastedText reports whether the inserted text is usable rather than empty or binary image noise.
func (c *Composer) pastedText(before composerSnap) bool {
	start, end := inserted(before.value, c.ta.Value())
	return clipimage.Usable(string([]rune(c.ta.Value())[start:end]))
}

// placeImage inserts the saved image label at the cursor and notifies the user with dimensions, size, and undo shortcut.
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
