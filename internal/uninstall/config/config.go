package config

const (
	Key = "uninstall"
	// StopWait is how long other icebath processes get to close after an uninstall asks them to, before they are ended with their child
	// processes.
	StopWait = Key + ".stop_wait"
)
