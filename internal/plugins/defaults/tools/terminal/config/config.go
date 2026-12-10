package config

import (
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

const (
	Key = toolsconfig.Key + ".terminal"
	// Maximum foreground timeout before commands move to the background; task runners can override this limit
	MaxForeground = toolsconfig.MaxForeground
	// Automatically enable completion notifications for awaited quiet background processes
	WaitNotify = Key + ".process_wait_auto_notify"
	// User-provided machine description appended to the terminal environment prompt section
	EnvironmentHint = Key + ".environment_hint"
)

const (
	// Config section key for user-opened terminal windows
	Windows = appconfig.Key + ".terminal"
	// Shell command and scrollback line count for terminal windows
	Shell      = Windows + ".shell"
	Scrollback = Windows + ".scrollback"
)

// Picker identifier for available system shells
const PickShell = "shell"
