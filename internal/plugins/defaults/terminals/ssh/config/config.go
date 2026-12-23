package config

import terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"

const (
	Key = terminalconfig.Key + ".ssh"
	// Remote host, account, and port settings.
	Host = Key + ".host"
	User = Key + ".user"
	Port = Key + ".port"
	// Optional private key file; defaults to the SSH agent and standard keys.
	KeyFile = Key + ".key"
	// Preserves exported environment variables across commands.
	Persistent = Key + ".persistent"
)
