package wm

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/display"
)

// Mouse tracking the terminal is asked for by the setting's value, every move for a value it does not name
func Tracking(value string) tea.MouseMode {
	switch value {
	case display.MouseClicks:
		return tea.MouseModeCellMotion
	case display.MouseOff:
		return tea.MouseModeNone
	}
	return tea.MouseModeAllMotion
}

// WithMouse asks the terminal for the mouse tracking that the setting value selects
func WithMouse(value string) Option {
	return func(m *Model) { m.SetMouse(value) }
}

// Sets the mouse tracking the next frame asks the terminal for, by the setting's value
func (m *Model) SetMouse(value string) {
	m.mouse = Tracking(value)
	m.owed = true
}
