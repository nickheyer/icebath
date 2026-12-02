package config

const (
	Key = "loops"
	// Most wakeups one loop makes before it pauses, when it sets no number of runs of its own
	MaxTicks = Key + ".max_ticks"
	// Shortest time between two wakeups of a loop with an interval
	MinInterval = Key + ".min_interval"
	// Shortest and longest wait a loop with no interval chooses
	Floor   = Key + ".paced_floor"
	Ceiling = Key + ".paced_ceiling"
)
