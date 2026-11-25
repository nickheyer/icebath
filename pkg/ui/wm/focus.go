package wm

// Whether the terminal said it lost the focus of the desktop, the person looking at another window
func (m *Model) Blurred() bool { return m.blurred }

// Whether the terminal has said anything of its focus yet, which a terminal that reports focus does as it gains or loses it
func (m *Model) FocusReported() bool { return m.focusSeen }
