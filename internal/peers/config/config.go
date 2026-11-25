package config

// Settings of the peers of a profile
const (
	Key = "peers"
	// Other icebaths the profile reaches, by the name it gives each: the address of its server, the profile there and a note
	List = Key + ".list"
)

// Fields of a peer
const (
	URL     = "url"
	Profile = "profile"
	Note    = "note"
)

// Start of the variable of the profile's .env that holds the key of a peer, before its name in capitals
const KeyPrefix = "ICEBATH_PEER_"
