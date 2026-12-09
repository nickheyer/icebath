package tui

import (
	tea "charm.land/bubbletea/v2"

	base "github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// LanguageSetting is the kit setting name that carries a window language change to the cards.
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

// explicitBidi and implicitBidi set the terminal bidirectional support mode. In explicit mode the terminal shows cells in the order it
// receives them, which a right-to-left window needs because the window orders the cells itself. Implicit mode restores the terminal
// default, where the terminal reorders right-to-left text itself.
const (
	explicitBidi = "\x1b[8l"
	implicitBidi = "\x1b[8h"
)

// speak switches the window to the language and does nothing when l is nil or already in use. It repaints every card, sends the change
// to the cards as a kit setting, and opens the current overlay screen again with the same argument, so the text that the screen built when
// it opened also uses the language. While the window draws a right-to-left language, the terminal gets explicit bidirectional mode and
// keeps the cell order unchanged, and the terminal gets implicit mode back after a switch to a left-to-right language.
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
