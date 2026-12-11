package config

import "github.com/nickheyer/icebath/v2/internal/config"

const (
	Key = "profiles"
	// Active is the setting key screens follow to detect profile switches; its value is the active profile name.
	Active = Key + ".active"
	// Start is the default profile for new terminals when no profile is specified.
	Start = Key + ".start"
	// ActiveEnv is the environment variable that selects a profile for one run; icebath sets it on spawned processes.
	ActiveEnv = config.ProfileVariable
	// HomeEnv is the environment variable for the icebath data directory or a specific profile directory.
	HomeEnv = config.HomeVariable
	// WindowEnv is the environment variable identifying the profile on the calling window's remote server.
	WindowEnv = config.WindowVariable
	// DescribeTask is the helper model task that writes profile descriptions.
	DescribeTask = "profile_describer"
	// Isolated lists only the profile a server started on, for a server dedicated to one profile.
	Isolated = Key + ".isolated"
)
