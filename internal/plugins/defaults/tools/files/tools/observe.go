package tools

import "github.com/lotekrelay/icebath/v2/internal/tools"

// Ran resets consecutive read/search counters and clears dedup/missing caches when an external provider executes a tool.
func (r *registrant) Ran(call *tools.Call) {
	// Ignore calls without an environment config because they have no associated profile.
	if call.Env == nil || call.Env.Config == nil {
		return
	}
	for _, t := range r.memory.tracksFor(call.Env.Config, call.SessionID) {
		r.memory.other(t)
	}
}
