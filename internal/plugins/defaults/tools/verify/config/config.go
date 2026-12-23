package config

import toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"

const (
	Key = toolsconfig.Key + ".verify"
	// Verification reminder settings for stop-time edit checks, guidance, and hook nudge limits.
	OnStop    = Key + ".on_stop"
	Guidance  = Key + ".guidance"
	MaxNudges = Key + ".max_nudges"
	// Per-reply stop-check limit, monitored file types, and custom instructions (overridden by project .icebath/verify.md).
	StopNudges = Key + ".stop_nudges"
	Kinds      = Key + ".kinds"
	Words      = Key + ".words"
)

// File categories eligible for verification checks.
const (
	KindCode   = "code"
	KindConfig = "config"
	KindProse  = "prose"
)

// ProjectWords is the project-relative path that overrides custom verification instructions.
const ProjectWords = ".icebath/verify.md"

// Toolset and UI group names for the verify plugin.
const (
	Toolset = "verify"
	Group   = "Verify"
)

// Valid values for OnStop.
const (
	Auto = "auto"
	On   = "on"
	Off  = "off"
)
