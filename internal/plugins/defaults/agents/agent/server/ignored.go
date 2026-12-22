package server

import "errors"

// A session started in safe mode or with the user's settings ignored reads only the defaults, so a command run there that changes a
// profile setting would edit settings the session cannot see, and the next session would start from a change nobody saw take effect.
// Such a session refuses those changes, while a command that changes only the session itself still works.

// errIgnoredSettings refuses a profile setting change asked for from a session that ignores the profile's settings.
var errIgnoredSettings = errors.New("This session ignores the profile's settings because it started in safe mode or without user " +
	"settings, so the profile setting was not changed. Change it from a session that uses the profile's settings.")

// ignoresSettings reports whether r's session reads only the default settings instead of the profile's.
func (r *run) ignoresSettings() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.overrides != nil && r.overrides.Bare
}

// profileWrites refuses a change to the profile's settings asked for from r when its session ignores them.
func (a *Agent) profileWrites(r *run) error {
	if r.ignoresSettings() {
		return errIgnoredSettings
	}
	return nil
}
