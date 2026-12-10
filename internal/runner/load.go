package runner

import (
	"fmt"
	"maps"

	"github.com/rs/zerolog/log"
)

// followed invokes tell on every registered Follower outside r.mu, logging and isolating any panic.
func (r *Runner) followed(tell func(follower Follower)) {
	for _, registrant := range r.all() {
		follower, ok := registrant.(Follower)
		if !ok {
			continue
		}
		func() {
			defer func() {
				if p := recover(); p != nil {
					log.Error().Str("follower", fmt.Sprintf("%T", follower)).Interface("panic", p).Msg("A run follower panicked")
				}
			}()
			tell(follower)
		}()
	}
}

// Load summarizes active work in this runner: live runs, background tasks per profile, and pending deliveries.
type Load struct {
	Runs     []Record
	Busy     map[string]int
	Retrying map[string]int
}

// Load returns an in-memory snapshot of active work in this process.
func (r *Runner) Load() Load {
	r.mu.Lock()
	runs := make([]*Run, 0, len(r.live))
	for _, run := range r.live {
		runs = append(runs, run)
	}
	load := Load{Busy: maps.Clone(r.busy), Retrying: maps.Clone(r.retrying)}
	r.mu.Unlock()
	for _, run := range runs {
		load.Runs = append(load.Runs, r.Record(run))
	}
	return load
}
