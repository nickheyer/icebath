package config

const (
	Key = "doctor"
	// Timeout is the maximum duration for Local and Online checks.
	Timeout = Key + ".timeout"
	// LiveTimeout is the maximum duration for Live checks.
	LiveTimeout = Key + ".live_timeout"
	// RepairTimeout is the maximum duration for a single repair.
	RepairTimeout = Key + ".repair_timeout"
	// Parallel is the maximum number of checks run concurrently.
	Parallel = Key + ".parallel"
	// Dismissed stores "<check>/<finding>" references excluded from diagnostic totals.
	Dismissed = Key + ".dismissed"
)
