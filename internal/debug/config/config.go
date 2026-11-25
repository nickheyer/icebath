package config

const (
	Key = "debug"
	// Lines of the end of each log the report carries, where the log names none of its own
	Lines = Key + ".lines"
	// How long a paste stays where it was shared before it is deleted, and how long one a service can't delete is asked to stay
	Retention = Key + ".retention"
	// Paste services tried in this order, those it leaves out after them in the order they are registered
	Services = Key + ".services"
	// How long one upload may take before the next service is tried
	Timeout = Key + ".timeout"
	// Most of the end of a log shared whole beside the report, in bytes
	Whole = Key + ".whole_size"
)
