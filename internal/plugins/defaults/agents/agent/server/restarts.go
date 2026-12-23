package server

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
)

// restarts tracks per-step retry attempts (steers or fallbacks) since the last model response.
type restarts struct {
	n int
}

// again increments the restart count and reports whether it remains within limit.
func (s *restarts) again(limit int) bool {
	s.n++
	return s.n <= limit
}

// answered resets the restart counter after a model response.
func (s *restarts) answered() {
	s.n = 0
}

// fallbackLeft reports whether any entry in the profile's fallback chain has not been tried yet.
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
