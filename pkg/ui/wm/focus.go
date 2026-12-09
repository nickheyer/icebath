package wm

// Blurred reports whether the terminal reported that it lost the desktop focus because the user is looking at another window.
func (m *Model) Blurred() bool { return m.blurred }

// FocusReported reports whether the terminal has sent any focus event. A terminal that reports focus sends an event when it gains or loses
// the focus.
func (m *Model) FocusReported() bool { return m.focusSeen }
