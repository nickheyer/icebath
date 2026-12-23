package config

import (
	"strings"

	hooksconfig "github.com/lotekrelay/icebath/v2/internal/hooks/config"
)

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

// Picker kind that lists the tools a hook or webhook matcher can name.
const PickTools = "tool-pattern"

// All is the matcher that names every tool, the same as no matcher.
const All = "*"

// Every reports whether a written matcher names every tool: nothing, or All.
func Every(matcher string) bool {
	matcher = strings.TrimSpace(matcher)
	return matcher == "" || matcher == All
}

// Parts splits a tool matcher at each | outside parentheses and brackets, skipping escaped characters, and drops blank alternatives.
// An alternative keeps its spaces, as the pattern matches them.
func Parts(matcher string) []string {
	var out []string
	depth, start, escaped := 0, 0, false
	for i, r := range matcher {
		switch {
		case escaped:
			escaped = false
		case r == '\\':
			escaped = true
		case r == '(' || r == '[':
			depth++
		case r == ')' || r == ']':
			depth = max(0, depth-1)
		case r == '|' && depth == 0:
			out = append(out, matcher[start:i])
			start = i + 1
		}
	}
	out = append(out, matcher[start:])
	kept := out[:0]
	for _, part := range out {
		if strings.TrimSpace(part) != "" {
			kept = append(kept, part)
		}
	}
	return kept
}
