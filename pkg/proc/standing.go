package proc

// Readings of one process's start time on this host may drift by this many units
const startDrift = 200

// Whether two start times name the same incarnation of a process
func SameStart(recorded, current int64) bool {
	return max(current-recorded, recorded-current) <= startDrift
}

// Whether the process that had the pid when StartTime gave start for it still runs, and whether the system told: it does not while a
// process this one may not look at has the pid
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
