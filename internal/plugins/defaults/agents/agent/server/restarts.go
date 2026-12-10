package server

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

// Times a turn started the same step again since the model last answered: for guidance that came while it waited on a failing provider,
// and for a fallback model taking over. Past the limit the turn ends, so a provider that keeps failing never holds the turn forever
type restarts struct {
	n int
}

// again counts one more restart of the step, and reports whether it stays within the limit
func (s *restarts) again(limit int) bool {
	s.n++
	return s.n <= limit
}

// answered starts the count over, as the model answered a call of the turn
func (s *restarts) answered() {
	s.n = 0
}

// fallbackLeft reports whether an entry of the profile's fallback chain was not tried since the main model failed, so a fallback model
// can still take over
func (a *Agent) fallbackLeft(r *run, settings *config.Config) bool {
	chain := a.chain(settings)
	r.mu.Lock()
	defer r.mu.Unlock()
	var tried map[string]bool
	if r.failover != nil {
		tried = r.failover.tried
	}
	for _, next := range chain {
		if !tried[next.Key()] {
			return true
		}
	}
	return false
}
