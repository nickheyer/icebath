package wm

// SetReadout sets the readout that the bar shows as its last dial, such as the frame rate, in its level's color. A nil read removes the
// readout.
func (m *Model) SetReadout(read func() (string, Level)) {
	m.readout = read
	m.barGen++
	m.owed = true
}

// readoutDial returns the readout as a dial, and false while there is no readout or it says nothing.
func (m *Model) readoutDial() (Segment, bool) {
	if m.readout == nil {
		return Segment{}, false
	}
	text, level := m.readout()
	if text == "" {
		return Segment{}, false
	}
	return Segment{Text: text, Style: levelStyle(level)}, true
}

// levelStyle returns the color role a dial takes for a level, the color the level's toasts show it in.
func levelStyle(level Level) SegmentStyle {
	switch level {
	case Success:
		return Good
	case Warn:
		return Warm
	case Error:
		return Bad
	}
	return Cool
}
