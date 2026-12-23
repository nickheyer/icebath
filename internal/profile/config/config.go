package config

import "github.com/lotekrelay/icebath/v2/internal/config"

const (
	Key = "profiles"
	// Start is the profile the server starts on and that calls naming no profile use.
	Start = Key + ".start"
	// ActiveEnv is the environment variable that selects a profile for one run; icebath sets it on spawned processes.
	ActiveEnv = config.ProfileVariable
	// HomeEnv is the environment variable for the icebath data directory or a specific profile directory.
	HomeEnv = config.HomeVariable
	// ServerProfileEnv is the environment variable naming the profile a client program uses on a remote server, carried to the programs
	// it starts.
	ServerProfileEnv = config.ServerProfileVariable
	// DescribeTask is the helper model task that writes profile descriptions.
	DescribeTask = "profile_describer"
	// Isolated lists only the profile a server started on, for a server dedicated to one profile.
	Isolated = Key + ".isolated"
)
