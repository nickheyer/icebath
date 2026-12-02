package wm

import tea "charm.land/bubbletea/v2"

// How much of the mouse the app follows, as the setting of the mouse names it
const (
	// Every move: hover, clicks, drags and the wheel
	MouseAll = "all"
	// Clicks, drags and the wheel, no hover
	MouseClicks = "clicks"
	// Nothing: the terminal keeps the mouse, its selection and its taps to itself
	MouseOff = "off"
)

// Mouse tracking the terminal is asked for by the setting's value, every move for a value it does not name
func Tracking(value string) tea.MouseMode {
	switch value {
	case MouseClicks:
		return tea.MouseModeCellMotion
	case MouseOff:
		return tea.MouseModeNone
	}
	return tea.MouseModeAllMotion
}

// Asks the terminal for the mouse tracking of the setting's value
func WithMouse(value string) Option {
	return func(m *Model) { m.SetMouse(value) }
}

// Sets the mouse tracking the next frame asks the terminal for, by the setting's value
func (m *Model) SetMouse(value string) {
	m.mouse = Tracking(value)
	m.owed = true
}
