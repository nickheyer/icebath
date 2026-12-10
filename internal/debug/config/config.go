package config

const (
	Key = "debug"
	// Default trailing line count included from each log.
	Lines = Key + ".lines"
	// Retention duration before uploaded pastes are deleted (or requested expiry for non-deletable services).
	Retention = Key + ".retention"
	// Preferred upload service order; unlisted services are tried last.
	Services = Key + ".services"
	// Per-service upload timeout before falling back to the next service.
	Timeout = Key + ".timeout"
	// Maximum trailing bytes attached per full log.
	Whole = Key + ".whole_size"
)
