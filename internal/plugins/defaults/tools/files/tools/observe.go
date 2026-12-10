package tools

import "github.com/nickheyer/icebath/v2/internal/tools"

// Ran resets consecutive read/search counters and clears dedup/missing caches when an external provider executes a tool.
func (r *registrant) Ran(call *tools.Call) {
	// Ignore calls without an environment config because they have no associated profile.
	if call.Env == nil || call.Env.Config == nil {
		return
	}
	r.memory.mu.Lock()
	t := r.memory.sessions[sessionKey(call.Env.Config, call.SessionID)]
	r.memory.mu.Unlock()
	if t != nil {
		r.memory.other(t)
	}
}
