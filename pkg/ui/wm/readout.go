package wm

import (
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// Sets the readout painted over the bottom right corner of every frame, such as the frame rate, nil for none
func (m *Model) SetReadout(read func() (string, Level)) { m.readout = read }

// What the readout is drawn from
type readoutKey struct {
	look  uint64
	text  string
	level Level
	width int
}

// Paints the readout over the bottom right corner in the color of its level, one blank column from the edge when there is room, styled
// again only when its text, its level, the theme or the width changed
func (m *Model) paintReadout() {
	if m.readout == nil || m.height < 1 || m.width < 1 {
		return
	}
	text, level := m.readout()
	s := m.reading.of(m, readoutKey{look: m.look, text: text, level: level, width: m.width}, func() string {
		_, fg := levelLook(level, m.theme)
		padded := ansi.Truncate(" "+text+" ", m.width, "")
		return lipgloss.NewStyle().Background(m.theme.Surface).Foreground(fg).Render(padded)
	})
	s.draw(m.buf, max(m.width-s.width-1, 0), m.height-1)
}
