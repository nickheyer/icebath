package term

import (
	"runtime"
	"strings"
	"sync"
)

// termEnv lists default terminal environment variables set for child processes, each a name and its value, in the order they are set.
var termEnv = [...][2]string{{"TERM", "xterm-256color"}, {"COLORTERM", "truecolor"}, {"TERM_PROGRAM", "icebath"}}

// termVariable reports whether key names one of the termEnv variables.
func termVariable(key string) bool {
	for _, variable := range termEnv {
		if variable[0] == key {
			return true
		}
	}
	return false
}

// defaultPath caches the default shell lookup once to avoid repeated disk scans.
var defaultPath = sync.OnceValue(defaultShell)

// DefaultShell returns the default shell Command; the first call searches disk and should run outside the UI loop.
func DefaultShell() Command { return Command{Path: defaultPath()} }

// Environ returns base with terminal environment variables applied and stale size variables stripped.
func Environ(base []string, version string) []string {
	out := make([]string, 0, len(base)+len(termEnv)+1)
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if termVariable(key) || key == "TERM_PROGRAM_VERSION" || key == "LINES" || key == "COLUMNS" {
			continue
		}
		out = append(out, kv)
	}
	for _, variable := range termEnv {
		out = append(out, variable[0]+"="+variable[1])
	}
	if version != "" {
		out = append(out, "TERM_PROGRAM_VERSION="+version)
	}
	return out
}
