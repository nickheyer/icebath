package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	pause *pause.Pause
}

// Registers the check of the emergency stop: a stop in force holds every job, webhook, loop and message, which its repair lifts
func Register(host *doctor.Doctor, ps *pause.Pause) {
	host.Register(checks{pause: ps})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "pause.stop", Title: "Emergency stop", Area: doctor.AreaAutomation, Order: 5, Run: c.stop}}
}

// Each stop in force that holds the profile: nothing of it starts on its own while it does
func (c checks) stop(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, stop := range c.pause.Stops() {
		if stop.Profile != "" && stop.Profile != cfg.Profile() {
			continue
		}
		scope := stop.Profile
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: strs.Capital(stop.Scope()) + " is paused, so nothing starts on its own",
			Detail: stop.Since(), Key: "stop:" + stop.Profile,
			Fix: "Lift it with /unpause once what made you pause it is settled. Jobs, webhooks and loops held meanwhile are taken up then.",
			Repair: func(ctx context.Context) (string, error) {
				lifted, err := c.pause.Lift(ctx, scope)
				still, held := c.pause.Paused(cfg.Profile())
				return pause.Lifted(lifted, still, held), err
			}})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Nothing is paused"})
	}
	return out, nil
}
