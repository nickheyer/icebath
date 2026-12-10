package config

const (
	Key = "status"
	// Maximum duration per report section before it is skipped and counted as late
	Timeout = Key + ".timeout"
	// Maximum duration for deep reports that perform network service checks
	CheckTimeout = Key + ".check_timeout"
)
