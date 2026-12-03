package config

// Settings of the relay, the profile's providers served over HTTP to programs of the person's that hold a key of it
const (
	Key = "relay"
	// The relay takes requests while icebath runs
	Enabled = Key + ".enabled"
	// Address and port it takes them at, and whether one other computers reach may be taken
	Address = Key + ".address"
	Remote  = Key + ".remote"
	// Providers of the profile programs may reach through it, every one when empty
	Providers = Key + ".providers"
)

// Address the relay takes when the settings name none
const DefaultAddress = "127.0.0.1:8652"

// Name of the relay as a service of the runner, and of its screen and slash word
const Name = "relay"

// Folder of a profile the relay keeps its clients in, the file of them, and the log of the requests it served
const (
	Folder      = "relay"
	ClientsName = "clients.json"
	LogName     = "relay.log"
)

// Start of every key the relay makes
const KeyPrefix = "icebath-relay-"

// What every page and answer about the relay tells of the terms of the providers
const Notice = "Your providers' terms decide whether their subscriptions may serve other programs. You answer for what goes through " +
	"the relay."
