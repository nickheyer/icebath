package proc

// Maximum allowed jitter between two start-time readings for the same process.
const startDrift = 200

// SameStart reports whether two start timestamps match within startDrift.
func SameStart(recorded, current int64) bool {
	return max(current-recorded, recorded-current) <= startDrift
}

// Fares reports whether pid is still the same process started at start, and whether start time could be verified.
func Fares(pid int, start int64) (runs, told bool) {
	running, current, known := Standing(pid)
	switch {
	case !running:
		return false, true
	case !known:
		return false, false
	}
	return SameStart(start, current), true
}
