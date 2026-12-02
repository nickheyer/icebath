package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "simplex"

// Settings each profile has for SimpleX Chat
const (
	Key = gatewayconfig.Key + "." + Name
	// Address of the socket the simplex-chat program listens on
	SocketURL = Key + ".ws_url"
	// People who ask to connect are taken as contacts without being asked
	AutoAccept = Key + ".auto_accept"
)

// Where the simplex-chat program listens when it is started as the settings say to. The profile names the address itself, as naming
// it is what says the program is there to connect to
const UsualSocketURL = "ws://127.0.0.1:5225"
