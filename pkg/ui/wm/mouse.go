package wm

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/display"
)

// Tracking maps a mouse tracking setting value to a tea.MouseMode, defaulting to tea.MouseModeAllMotion.
func Tracking(value string) tea.MouseMode {
	switch value {
	case display.MouseClicks:
		return tea.MouseModeCellMotion
	case display.MouseOff:
		return tea.MouseModeNone
	}
	return tea.MouseModeAllMotion
}

// WithMouse configures the initial mouse tracking mode from the setting value.
func WithMouse(value string) Option {
	return func(m *Model) { m.SetMouse(value) }
}

// SetMouse updates the mouse tracking mode from the setting value.
func (m *Model) SetMouse(value string) {
	m.mouse = Tracking(value)
	m.owed = true
}
