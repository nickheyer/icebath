package config

const (
	Key = "migrate"
	// Enables the one-time startup prompt for detected external agent setups.
	Offer = Key + ".offer"
	// Enables automatic snapshot backup of all profiles before importing.
	Snapshot = Key + ".snapshot"
	// Maximum number of sessions imported per run, newest first.
	Sessions = Key + ".sessions"
)
