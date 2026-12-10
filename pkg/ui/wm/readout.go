package wm

// SetReadout configures a callback for the trailing bar dial (such as frame rate), or nil to clear it.
func (m *Model) SetReadout(read func() (string, Level)) {
	m.readout = read
	m.barGen++
	m.owed = true
}

// readoutDial builds the readout Segment, returning false when unset or empty.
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

// levelStyle maps a notification Level to its dial SegmentStyle.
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
