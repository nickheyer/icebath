package terminal

import (
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// Poll interval while waiting for jobs on exit.
const lingerPoll = time.Second

// Linger waits until deadline or ctx cancellation for notify_on_complete jobs in session, flushing their completions immediately.
func (r *Jobs) Linger(ctx context.Context, session string, deadline time.Time) (waited, running []string) {
	var pending []*Job
	r.mu.Lock()
	for _, table := range []map[string]*Job{r.running, r.finished} {
		for _, j := range table {
			j.mu.Lock()
			notify := j.notify
			j.mu.Unlock()
			if notify && j.Session == session && !j.completed.isSet() {
				pending = append(pending, j)
			}
		}
	}
	r.mu.Unlock()
	limit := time.Until(deadline)
	if len(pending) == 0 || limit <= 0 {
		return nil, nil
	}
	for _, j := range pending {
		waited = append(waited, j.ID)
	}
	log.Info().Msgf("Exit linger (up to %gs) for %d notify_on_complete background process(es): %s", limit.Seconds(),
		len(pending), strings.Join(waited, ", "))
	stopped := false
	for _, j := range pending {
		for !j.completed.isSet() && !stopped {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				break
			}
			if ctx.Err() != nil {
				stopped = true
				break
			}
			r.reconcile(j, true)
			if r.refresh(j) == nil || j.completed.isSet() {
				break
			}
			j.completed.wait(min(remaining, lingerPoll))
		}
		if !j.completed.isSet() {
			running = append(running, j.ID)
		}
	}
	if len(running) > 0 {
		log.Warn().Msgf("Exit linger timed out after %gs with %d background process(es) still running: %s. They may be killed "+
			"when this process exits.", limit.Seconds(), len(running), strings.Join(running, ", "))
	}
	r.flush(session)
	return waited, running
}
