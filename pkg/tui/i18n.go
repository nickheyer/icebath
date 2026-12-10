package tui

import (
	tea "charm.land/bubbletea/v2"

	base "github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// LanguageSetting is the kit setting key for the active window language.
const LanguageSetting = "language"

// LanguageMsg reports that the window switched to another language.
type LanguageMsg struct {
	Language *base.Language
}

// Language returns a command that switches the window to language l. It returns nil when l is nil.
func Language(l *base.Language) tea.Cmd {
	if l == nil {
		return nil
	}
	return func() tea.Msg { return LanguageMsg{Language: l} }
}

// explicitBidi disables terminal-side bidi reordering (used for RTL UIs that reorder cells directly); implicitBidi restores default terminal reordering.
const (
	explicitBidi = "\x1b[8l"
	implicitBidi = "\x1b[8h"
)

// speak switches the window language to l, repaints cards, updates terminal bidi mode if directionality changed, and reopens any active overlay.
func (k *Kit) speak(l *base.Language) tea.Cmd {
	if l == nil || lang.Window() == l {
		return nil
	}
	was := lang.RightToLeft()
	lang.Use(l)
	k.WM.Repaint()
	cards.Stir()
	cmds := []tea.Cmd{k.Set(LanguageSetting, l.ID())}
	switch {
	case l.RightToLeft() && !was:
		cmds = append(cmds, tea.Raw(explicitBidi))
	case was && !l.RightToLeft():
		cmds = append(cmds, tea.Raw(implicitBidi))
	}
	if opened := k.opened; opened.card != nil && k.WM.Overlay() == opened.card {
		cmds = append(cmds, k.open(opened.screen, opened.argument))
	}
	return tea.Batch(cmds...)
}
