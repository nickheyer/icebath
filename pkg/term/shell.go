package term

import (
	"strings"
	"sync"
)

// termEnv lists default terminal environment variables set for child processes.
var termEnv = map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor", "TERM_PROGRAM": "icebath"}

// defaultPath caches the default shell lookup once to avoid repeated disk scans.
var defaultPath = sync.OnceValue(defaultShell)

// DefaultShell returns the default shell Command; the first call searches disk and should run outside the UI loop.
func DefaultShell() Command { return Command{Path: defaultPath()} }

// Environ returns base with terminal environment variables applied and stale size variables stripped.
func Environ(base []string, version string) []string {
	out := make([]string, 0, len(base)+len(termEnv)+1)
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(key)
		if _, drop := termEnv[upper]; drop || upper == "TERM_PROGRAM_VERSION" || upper == "LINES" || upper == "COLUMNS" {
			continue
		}
		out = append(out, kv)
	}
	for _, key := range []string{"TERM", "COLORTERM", "TERM_PROGRAM"} {
		out = append(out, key+"="+termEnv[key])
	}
	if version != "" {
		out = append(out, "TERM_PROGRAM_VERSION="+version)
	}
	return out
}
