package config

const (
	Key = "loops"
	// Default maximum wakeups before a loop pauses when no explicit --times limit is set.
	MaxTicks = Key + ".max_ticks"
	// Minimum allowed interval between fixed-interval loop wakeups.
	MinInterval = Key + ".min_interval"
	// Minimum and maximum backoff delays for auto-paced loops without a fixed interval.
	Floor   = Key + ".paced_floor"
	Ceiling = Key + ".paced_ceiling"
)
