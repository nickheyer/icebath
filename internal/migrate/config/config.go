package config

const (
	Key = "migrate"
	// A profile is told once, as it first starts, of the setups of other agent programs found on this computer
	Offer = Key + ".offer"
	// A quick snapshot of every profile is taken before an import writes anything
	Snapshot = Key + ".snapshot"
	// Most conversations of a program one import brings in, the newest first
	Sessions = Key + ".sessions"
)
