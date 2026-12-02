package config

const (
	Key = "status"
	// Longest each part of a report may take before it is left out and counted as late
	Timeout = Key + ".timeout"
	// Longest the report with the checks that reach out may take, such as whether each provider answers
	CheckTimeout = Key + ".check_timeout"
)
