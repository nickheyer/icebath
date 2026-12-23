package runner

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Upcoming is implemented by registrants whose background services start work for a profile on their own, such as a loop or heartbeat
// that wakes, or a task due on a board. Upcoming names that work, empty when there is none, so an idle server stays up for it; a
// registrant that cannot tell returns its error.
type Upcoming interface {
	Upcoming(ctx context.Context, cfg *config.Config) (string, error)
}

// Upcoming returns the first work a registrant starts on its own for cfg's profile, empty when there is none. A registrant that cannot
// tell returns its error, which keeps an idle server up rather than ending it before work it would have started.
func (r *Runner) Upcoming(ctx context.Context, cfg *config.Config) (string, error) {
	for _, registrant := range r.all() {
		upcoming, ok := registrant.(Upcoming)
		if !ok {
			continue
		}
		if why, err := upcoming.Upcoming(ctx, cfg); err != nil || why != "" {
			return why, err
		}
	}
	return "", nil
}
