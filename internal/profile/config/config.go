package config

import "github.com/nickheyer/icebath/v2/internal/config"

const (
	Key = "profiles"
	// Active is the key that screens follow to learn that the window switched profiles. Its value is the current profile's name
	Active = Key + ".active"
	// Start is the profile for a new terminal when the run does not pick a profile
	Start = Key + ".start"
	// ActiveEnv is the variable that picks the profile for one run. icebath sets it on every process it starts, to that process's profile
	ActiveEnv = config.ProfileVariable
	// Variable naming the folder of icebath's settings and profiles, or the folder of one profile in it
	HomeEnv = config.HomeVariable
	// Variable naming the profile on the server of another computer of the window an icebath was started from
	WindowEnv = config.WindowVariable
)
