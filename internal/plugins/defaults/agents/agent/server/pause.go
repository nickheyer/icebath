package server

import (
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/hooks"
)

// Hands over the emergency stop: why the replies of a profile may not start while icebath is paused, the notice of the stop. Empty while
// nothing holds the profile
func (a *Agent) Pausing(held func(profile string) string) {
	a.pausing.Store(&held)
}

// Why a turn of the run may not start now, the notice of the stop that holds its profile. Empty while nothing holds it
func (a *Agent) paused(r *run) string {
	held := a.pausing.Load()
	if held == nil {
		return ""
	}
	return (*held)(r.profileName())
}

// Stops the replies going on in the sessions of the profile, every profile's for an empty one, as /stop stops the reply of one session, as
// a stop of icebath comes into force. How many it stopped. The message each answered stays in its session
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
