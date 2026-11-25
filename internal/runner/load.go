package runner

import (
	"fmt"
	"maps"

	"github.com/rs/zerolog/log"
)

// Tells every registrant that follows the runs, outside the host's lock, a panic of one said in the log and the others told all the same
func (r *Runner) followed(tell func(follower Follower)) {
	for _, registrant := range r.all() {
		follower, ok := registrant.(Follower)
		if !ok {
			continue
		}
		func() {
			defer func() {
				if p := recover(); p != nil {
					log.Error().Str("follower", fmt.Sprintf("%T", follower)).Interface("panic", p).Msg("What follows the runs broke")
				}
			}()
			tell(follower)
		}()
	}
}

// What this icebath has going on now: its runs, and by profile the work in the background and the results waiting to be delivered of the
// profiles whose schedules it runs, as its keeper last counted them in their queues
type Load struct {
	Runs     []Record
	Busy     map[string]int
	Retrying map[string]int
}

// What this icebath has going on now, read from memory alone: the runs of this process, not those of another icebath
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
