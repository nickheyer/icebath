package config

import hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"

const (
	Key = hooksconfig.Key + ".shell"
	// Commands to run on agent events, a list of definitions by event name
	Events = Key + ".events"
	// Every hook the events name runs without asking first
	AutoAccept = Key + ".auto_accept"
	// Addresses agent events are posted to, a table of targets by a key of their own
	Outbound = Key + ".outbound"
	// The hooks folders of the profile and of every profile declare in their HOOK.yaml run
	Folders = Key + ".folders"
	// Hook folders, by the names of their folders, that are kept and do not run
	FoldersOff = Key + ".folders_off"
)

// Fields of one hook of the events setting
const (
	Command = "command"
	Matcher = "matcher"
	Timeout = "timeout"
	Block   = "fail_closed"
)

// Seconds a hook may take when its entry gives none, and the most it may take
const (
	HookTimeout    = 60
	MaxHookTimeout = 300
)

// Seconds a post may take when its webhook gives none, and the most it may take
const (
	PostTimeout    = 10
	MaxPostTimeout = 60
)

// Fields of one webhook of the outbound setting, besides the matcher and the time limit a hook has too
const (
	URL       = "url"
	Posted    = "events"
	Name      = "name"
	SecretEnv = "secret_env"
	Secret    = "secret"
)

// Kind of thing a value of tools names, a pattern of the names of the tools a hook or a webhook is for, by the name the hooks page registers
// its picker under
const PickTools = "tool-pattern"
