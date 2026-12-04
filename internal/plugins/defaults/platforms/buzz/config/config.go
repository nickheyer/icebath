package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "buzz"

// Settings each profile has for Buzz
const (
	Key = gatewayconfig.Key + "." + Name
	// The community's relay, and what the account is: its private key, or a file that holds it, otherwise the credentials the buzz program
	// keeps
	RelayURL    = Key + ".relay_url"
	PrivateKey  = Key + ".private_key"
	Credentials = Key + ".credentials_file"
	// The proof that the account's owner lets it sign in, on a community that asks for it
	AuthTag = Key + ".auth_tag"
	// Where the buzz program is, the channels the account hears in, and how it hears: over a connection it keeps open, or by asking
	// every so often
	Program      = Key + ".cli_path"
	Channels     = Key + ".channels"
	Transport    = Key + ".transport"
	PollInterval = Key + ".poll_interval"
	// Hosts besides the relay's own that files people send may be fetched from, and people the profile does not let in who get a mark for a
	// message that names the account rather than an answer
	AttachmentHosts = Key + ".attachment_hosts"
	ReactionOnly    = Key + ".reaction_only_users"
)

// How the account hears
const (
	TransportAuto   = "auto"
	TransportSocket = "websocket"
	TransportPoll   = "poll"
)
