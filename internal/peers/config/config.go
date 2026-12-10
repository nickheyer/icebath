package config

// Settings for remote peer connections.
const (
	Key = "peers"
	// List stores named remote peer entries
	List = Key + ".list"
)

// Peer config entry field keys.
const (
	URL     = "url"
	Profile = "profile"
	Note    = "note"
)

// KeyPrefix is the .env variable prefix for peer API keys
const KeyPrefix = "ICEBATH_PEER_"
