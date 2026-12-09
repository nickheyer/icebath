package tty

import (
	"fmt"
	"image/color"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// modes lists the terminal modes and decorations that a view requests: everything except the cells.
type modes struct {
	alt      bool
	focus    bool
	paste    bool
	mouse    tea.MouseMode
	title    string
	kitty    int
	cursor   *tea.Cursor
	curColor color.Color
	curStyle int
	fg, bg   color.Color
	progress *tea.ProgressBar
	status   *tea.ProgramStatus
}

// modesOf returns the terminal modes and decorations that v requests.
func modesOf(v *tea.View) modes {
	m := modes{alt: v.AltScreen, focus: v.ReportFocus, paste: !v.DisableBracketedPasteMode, mouse: v.MouseMode, title: v.WindowTitle,
		kitty: kittyFlags(v.KeyboardEnhancements), fg: v.ForegroundColor, bg: v.BackgroundColor}
	if v.Cursor != nil {
		c := *v.Cursor
		m.cursor = &c
		m.curColor = c.Color
		m.curStyle = cursorStyle(&c)
	}
	if v.ProgressBar != nil {
		p := *v.ProgressBar
		m.progress = &p
	}
	if v.ProgramStatus != nil {
		p := *v.ProgramStatus
		m.status = &p
	}
	return m
}

// kittyFlags returns the kitty keyboard flags for the requested enhancements. The disambiguate flag is always set.
func kittyFlags(k tea.KeyboardEnhancements) int {
	f := 1
	if k.ReportEventTypes {
		f |= ansi.KittyReportEventTypes
	}
	if k.ReportAlternateKeys {
		f |= ansi.KittyReportAlternateKeys
	}
	if k.ReportAllKeysAsEscapeCodes {
		f |= ansi.KittyReportAllKeysAsEscapeCodes
	}
	if k.ReportAssociatedText {
		f |= ansi.KittyReportAssociatedKeys
	}
	return f
}

// hexColor formats c in the lower-case #rrggbb form that OSC 10, 11 and 12 accept.
func hexColor(c color.Color) string {
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
}

// cursorStyle returns the DECSCUSR value for the cursor shape and blink setting, or 0 when c is nil.
func cursorStyle(c *tea.Cursor) int {
	if c == nil {
		return 0
	}
	s := int(c.Shape)*2 + 1
	if !c.Blink {
		s++
	}
	return s
}

// progressSeq returns the sequence that reports p, or the progress bar reset when p is nil.
func progressSeq(p *tea.ProgressBar) string {
	if p == nil {
		return ansi.ResetProgressBar
	}
	switch p.State {
	case tea.ProgressBarDefault:
		return ansi.SetProgressBar(p.Value)
	case tea.ProgressBarError:
		return ansi.SetErrorProgressBar(p.Value)
	case tea.ProgressBarIndeterminate:
		return ansi.SetIndeterminateProgressBar
	case tea.ProgressBarWarning:
		return ansi.SetWarningProgressBar(p.Value)
	}
	return ansi.ResetProgressBar
}

// samePtr reports whether a and b are both nil or point to equal values.
func samePtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// modeDelta appends to b the mode sequences that move the terminal from old to m. A nil old means a fresh terminal.
func modeDelta(b []byte, old *modes, m *modes) []byte {
	fresh := old == nil
	var o modes
	if !fresh {
		o = *old
	}
	if fresh || o.paste != m.paste {
		if m.paste {
			b = append(b, ansi.SetModeBracketedPaste...)
		} else if !fresh {
			b = append(b, ansi.ResetModeBracketedPaste...)
		}
	}
	if fresh || o.focus != m.focus {
		if m.focus {
			b = append(b, ansi.SetModeFocusEvent...)
		} else if !fresh {
			b = append(b, ansi.ResetModeFocusEvent...)
		}
	}
	if fresh || o.mouse != m.mouse {
		switch m.mouse {
		case tea.MouseModeNone:
			if !fresh && o.mouse != tea.MouseModeNone {
				b = append(b, ansi.ResetModeMouseButtonEvent+ansi.ResetModeMouseAnyEvent+ansi.ResetModeMouseExtSgr...)
			}
		case tea.MouseModeCellMotion:
			if !fresh && o.mouse == tea.MouseModeAllMotion {
				b = append(b, ansi.ResetModeMouseAnyEvent...)
			}
			b = append(b, ansi.SetModeMouseButtonEvent+ansi.SetModeMouseExtSgr...)
		case tea.MouseModeAllMotion:
			if !fresh && o.mouse == tea.MouseModeCellMotion {
				b = append(b, ansi.ResetModeMouseButtonEvent...)
			}
			b = append(b, ansi.SetModeMouseAnyEvent+ansi.SetModeMouseExtSgr...)
		}
	}
	b = titleDelta(b, o.title, m.title)
	if fresh || o.kitty != m.kitty || o.alt != m.alt {
		b = append(b, ansi.SetModifyOtherKeys2...)
		if fresh || o.alt != m.alt {
			b = append(b, ansi.PushKittyKeyboard(m.kitty)...)
		} else {
			b = append(b, ansi.KittyKeyboard(m.kitty, 1)...)
		}
		b = append(b, ansi.RequestKittyKeyboard...)
	}
	if m.cursor == nil {
		// The renderer keeps the last cursor color and style across temporary cursor hides, so OSC 12 and DECSCUSR resets do not break
		// the cursor blink.
		m.curColor = o.curColor
		m.curStyle = o.curStyle
	}
	for _, c := range [...]struct {
		now, was color.Color
		reset    string
		set      func(string) string
	}{
		{m.curColor, o.curColor, ansi.ResetCursorColor, ansi.SetCursorColor},
		{m.fg, o.fg, ansi.ResetForegroundColor, ansi.SetForegroundColor},
		{m.bg, o.bg, ansi.ResetBackgroundColor, ansi.SetBackgroundColor},
	} {
		if c.now == c.was {
			continue
		}
		if c.now == nil {
			b = append(b, c.reset...)
		} else {
			b = append(b, c.set(hexColor(c.now))...)
		}
	}
	if m.curStyle != o.curStyle {
		b = append(b, ansi.SetCursorStyle(m.curStyle)...)
	}
	if (fresh && m.progress != nil && m.progress.State != tea.ProgressBarNone) || (!fresh && !samePtr(o.progress, m.progress)) {
		b = append(b, progressSeq(m.progress)...)
	}
	if !samePtr(o.status, m.status) {
		if o.status != nil && (m.status == nil || m.status.ID != o.status.ID) {
			b = append(b, ansi.ClearProgramStatusID(o.status.ID)...)
		}
		if m.status != nil {
			b = append(b, ansi.SetProgramStatus(*m.status)...)
		}
	}
	return b
}

// modeUndo appends to b the sequences that undo the input and decoration modes in m. It also clears the reported program status, which
// describes the window and means nothing once the window closes or suspends to the shell. The next drawn frame reports the status again.
func modeUndo(b []byte, m *modes) []byte {
	if m.status != nil {
		b = append(b, ansi.ClearProgramStatusID(m.status.ID)...)
	}
	if m.paste {
		b = append(b, ansi.ResetModeBracketedPaste...)
	}
	if m.focus {
		b = append(b, ansi.ResetModeFocusEvent...)
	}
	if m.mouse != tea.MouseModeNone {
		b = append(b, ansi.ResetModeMouseButtonEvent+ansi.ResetModeMouseAnyEvent+ansi.ResetModeMouseExtSgr...)
	}
	b = titleDelta(b, m.title, "")
	if m.curStyle > 1 {
		b = append(b, ansi.SetCursorStyle(0)...)
	}
	if m.curColor != nil {
		b = append(b, ansi.ResetCursorColor...)
	}
	if m.bg != nil {
		b = append(b, ansi.ResetBackgroundColor...)
	}
	if m.fg != nil {
		b = append(b, ansi.ResetForegroundColor...)
	}
	if m.progress != nil && m.progress.State != tea.ProgressBarNone {
		b = append(b, ansi.ResetProgressBar...)
	}
	return b
}
