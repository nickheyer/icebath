package config

import hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"

const (
	Key = hooksconfig.Key + ".shell"
	// Shell commands to run on agent events, keyed by event name.
	Events = Key + ".events"
	// Skip approval prompts for configured hooks.
	AutoAccept = Key + ".auto_accept"
	// Outbound webhook targets keyed by target name.
	Outbound = Key + ".outbound"
	// Load hook folders declared by HOOK.yaml manifests.
	Folders = Key + ".folders"
	// Folder names of hook folders to keep disabled.
	FoldersOff = Key + ".folders_off"
)

// Field keys for a hook entry.
const (
	Command = "command"
	Matcher = "matcher"
	Timeout = "timeout"
	Block   = "fail_closed"
)

// Default and maximum hook runtime in seconds.
const (
	HookTimeout    = 60
	MaxHookTimeout = 300
)

// Default and maximum webhook request timeout in seconds.
const (
	PostTimeout    = 10
	MaxPostTimeout = 60
)

// Additional field keys for an outbound webhook entry.
const (
	URL       = "url"
	Posted    = "events"
	Name      = "name"
	SecretEnv = "secret_env"
	Secret    = "secret"
)

// Picker key registered by the Hooks screen for tool patterns.
const PickTools = "tool-pattern"
