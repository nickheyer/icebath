package proc

// SameStart reports whether two start timestamps identify the same process instance.
// Platforms with exact kernel timestamps require equality, while the ps fallback allows startDrift.
func SameStart(recorded, current int64) bool {
	if startDrift == 0 {
		return recorded == current
	}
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
