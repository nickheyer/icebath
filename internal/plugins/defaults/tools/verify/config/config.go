package config

import toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"

const (
	Key = toolsconfig.Key + ".verify"
	// Whether the agent is sent back to check the code it changed before it finishes a turn, the advice added to that, and how often a turn
	// may be sent back by the hooks that check its work
	OnStop    = Key + ".on_stop"
	Guidance  = Key + ".guidance"
	MaxNudges = Key + ".max_nudges"
	// How often one turn is sent back to check the files it changed, which kinds of files ask for a check, and words of the person's own
	// the agent is told in place of the built-in instruction; a project's own words, in the file Words names under its root, win over them
	StopNudges = Key + ".stop_nudges"
	Kinds      = Key + ".kinds"
	Words      = Key + ".words"
)

// Kinds of changed files that ask for a check: code, configuration, and prose such as documentation
const (
	KindCode   = "code"
	KindConfig = "config"
	KindProse  = "prose"
)

// File under a project's root whose text the agent is told in place of the built-in instruction when sent back to check its work there
const ProjectWords = ".icebath/verify.md"

// Toolset of the tool that runs a project's recipe, and the heading the app lists it and these options under
const (
	Toolset = "verify"
	Group   = "Verify"
)

// Values of on_stop
const (
	Auto = "auto"
	On   = "on"
	Off  = "off"
)
