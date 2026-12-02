package tui

import (
	tea "charm.land/bubbletea/v2"

	base "github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Name the cards are told a change of the window's language by, as a setting of the kit
const LanguageSetting = "language"

// The window speaks another language
type LanguageMsg struct {
	Language *base.Language
}

// Has the window speak the language from now on
func Language(l *base.Language) tea.Cmd {
	if l == nil {
		return nil
	}
	return func() tea.Msg { return LanguageMsg{Language: l} }
}

// Bidirectional support mode of a terminal: explicit, where the terminal shows the cells in the order they are sent, which a window drawn
// right to left asks for since it orders them itself; implicit, where the terminal orders right to left text, its own way back
const (
	explicitBidi = "\x1b[8l"
	implicitBidi = "\x1b[8h"
)

// Speaks the language from now on: every card drawn again in it, told of it as a setting of the kit, and the screen whose overlay is up
// opened again with its argument, so the text it made as it opened is said in the language too. A terminal that orders right to left
// text itself is told not to while the window draws a language written right to left, and to again after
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
