package config

import "github.com/nickheyer/icebath/v2/internal/config"

const (
	Key = "profiles"
	// Key the screens follow to hear that the window switched to another profile, its value the name of the profile it runs on now
	Active = Key + ".active"
	// Profile a new icebath opens with when nothing picks one for the run
	Start = Key + ".start"
	// Variable that picks the profile of one run, which icebath gives every process it starts as the profile that process is for
	ActiveEnv = config.ProfileVariable
	// Variable a launcher pins the profile of the processes it starts with, over ICEBATH_PROFILE
	PinnedEnv = config.PinnedVariable
	// Variable naming the folder of icebath's settings and profiles, or the folder of one profile in it
	HomeEnv = config.HomeVariable
	// Variable naming the profile on its server of the window an icebath was started from
	WindowEnv = config.WindowVariable
)
