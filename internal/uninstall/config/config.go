package config

const (
	Key = "uninstall"
	// StopWait is the grace period for other icebath processes to exit during an uninstall before forced termination.
	StopWait = Key + ".stop_wait"
)
