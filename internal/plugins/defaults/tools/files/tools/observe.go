package tools

import "github.com/nickheyer/icebath/v2/internal/tools"

// A provider that runs its own tools ran a call in the session, such as a command or a patch the Codex app ran: the session's reads and
// searches in a row start counting again, and the unchanged answers it got and the paths it found missing are forgotten, as after a call of
// the agent's that is not a read. The call is never taken for a read of these tools, whatever its name, as only their own reads are kept
func (r *registrant) Ran(call *tools.Call) {
	// A call of no settings names no profile, so no session's records are its own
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
