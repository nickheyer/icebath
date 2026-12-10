package wm

// Blurred reports whether the terminal has lost window focus.
func (m *Model) Blurred() bool { return m.blurred }

// FocusReported reports whether the terminal has delivered any focus or blur event.
func (m *Model) FocusReported() bool { return m.focusSeen }
