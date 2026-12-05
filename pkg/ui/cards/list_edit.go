package cards

import tea "charm.land/bubbletea/v2"

// EditCell opens a cell in the selected row for typing, starting from initial. The apply key passes the trimmed text to done.
func (l *List) EditCell(col int, initial string, done func(l *List, text string) tea.Cmd) {
	l.editCell(col, initial, func(_ *lister, text string) tea.Cmd { return done(l, text) })
}
