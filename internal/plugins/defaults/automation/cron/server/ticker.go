package server

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
)

// Ticks at once and then on a fixed rate of the Interval setting until the context ends, as alpha's built-in ticker: the time a tick takes
// is not added to the period, a tick that ran past it starts the rate again from now, and each tick in a row the open files ran out in
// doubles the wait up to 15 minutes. The claims a process that ended left are let go of first, as the built-in clock starts
func (s *Scheduler) ticking(ctx context.Context) {
	for _, profile := range s.host.Starting() {
		if released := s.recover(ctx, s.config.In(profile)); released > 0 {
			log.Warn().Str("profile", profile).Int("fires", released).Msg("Fires of scheduled jobs a process that ended left were let go of")
		}
	}
	failures := 0
	next := time.Now()
	for ctx.Err() == nil {
		s.tick(ctx)
		if s.pulse.ranOut() {
			failures++
			log.Warn().Int("ticks", failures).Msg("The open files ran out while looking for jobs due, so the next look waits longer")
		} else {
			failures = 0
		}
		wait := clocks.Wait(max(s.config.GetDuration(cronconfig.Tick), time.Second), failures)
		next = clocks.Next(next, time.Now(), wait)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
