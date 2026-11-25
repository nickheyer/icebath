package config

const (
	Key = "uninstall"
	// How long other icebath processes get to close once an uninstall told them to, before they are ended with what they started
	StopWait = Key + ".stop_wait"
)
