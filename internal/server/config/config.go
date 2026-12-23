package config

import "github.com/lotekrelay/icebath/v2/internal/config"

const (
	Key     = "server"
	Address = Key + ".address"
	Token   = Key + ".token"
	// External URL where other icebath instances reach this server (for example, https://spark.example.com).
	PublicURL = Key + ".public_url"
	// Grace period between SIGTERM and SIGKILL for remaining container or orphaned processes at shutdown.
	KillGrace = Key + ".kill_grace"
	// Open-file soft limit requested at startup (0 uses the OS default).
	OpenFiles = Key + ".open_files"
	// Maximum glibc malloc arenas configured at startup on Linux (0 uses the glibc default).
	Arenas = Key + ".malloc_arenas"
	// Feeds systemd's watchdog while the server keeps answering, when the unit sets WatchdogSec.
	ServiceWatchdog = Key + ".service_watchdog"
)

// Port is the default TCP port an icebath server listens on.
const Port = "7433"

// AddressVariable overrides the configured listen address via environment variable (useful when publishing container ports).
const AddressVariable = "ICEBATH_SERVER_ADDRESS"

// TokenVariable gives the server its password in place of the saved one: the owner of a server in a container, or on a computer without
// a client, chooses the password a first client from another computer connects with. The settings read it as a launch variable: from
// the server's environment, the administrator's .env and the .env beside the program, never from a keys file, and it is never saved.
// No process the server starts inherits it.
const TokenVariable = config.ServerTokenVariable

// APIKeyVariable is the environment variable for a profile's HTTP API key. It is generated into the active profile's .env unless set in the environment.
const APIKeyVariable = "API_SERVER_KEY"

// APIKeyLength is the minimum length required for HTTP API keys.
const APIKeyLength = 16
