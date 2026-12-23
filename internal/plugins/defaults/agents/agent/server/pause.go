package server

import (
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
)

// Pausing registers a callback returning the active pause reason for a profile, or empty when unpaused.
func (a *Agent) Pausing(held func(profile string) string) {
	a.pausing.Store(&held)
}

// paused returns the active pause notice preventing turns for r's profile, or empty.
func (a *Agent) paused(r *run) string {
	held := a.pausing.Load()
	if held == nil {
		return ""
	}
	return (*held)(r.profileName())
}

// Halt stops active turns for profile (or all profiles if empty) and returns the count stopped.
func (a *Agent) Halt(profile string) int {
	a.mu.Lock()
	runs := slices.Collect(maps.Values(a.runs))
	a.mu.Unlock()
	stopped := 0
	for _, r := range runs {
		if profile != "" && r.profileName() != profile {
			continue
		}
		r.mu.Lock()
		if r.busy && r.halts(hooks.StopPaused) {
			stopped++
		}
		r.mu.Unlock()
	}
	return stopped
}
