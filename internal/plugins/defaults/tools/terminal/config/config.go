package config

import toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"

const (
	Key = toolsconfig.Key + ".terminal"
	// Maximum foreground timeout before commands move to the background; task runners can override this limit
	MaxForeground = toolsconfig.MaxForeground
	// Automatically enable completion notifications for awaited quiet background processes
	WaitNotify = Key + ".process_wait_auto_notify"
	// User-provided machine description appended to the terminal environment prompt section
	EnvironmentHint = Key + ".environment_hint"
	// Shell that runs a line typed after ! in a session: a path or a name on the server's computer, empty for the login shell
	LineShell = Key + ".line_shell"
	// Picker kind listing the shells of the server's computer
	PickShell = "shell"
)
