package cards

import tea "charm.land/bubbletea/v2"

// EditCell opens the selected row's cell at col for editing with initial text. Submitting passes the trimmed text to done.
func (l *List) EditCell(col int, initial string, done func(l *List, text string) tea.Cmd) {
	l.editCell(col, initial, func(_ *lister, text string) tea.Cmd { return done(l, text) })
}
