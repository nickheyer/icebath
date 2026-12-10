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

// Register adds the emergency stop check to the doctor.
func Register(host *doctor.Doctor, ps *pause.Pause) {
	host.Register(checks{pause: ps})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "pause.stop", Title: "Emergency stop", Area: doctor.AreaAutomation, Order: 5, Run: c.stop}}
}

// stop reports any active emergency stop affecting the current profile.
func (c checks) stop(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, stop := range c.pause.Stops() {
		if stop.Profile != "" && stop.Profile != cfg.Profile() {
			continue
		}
		scope := stop.Profile
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: strs.Capital(stop.Scope()) + " is paused and automatic work is disabled",
			Detail: stop.Since(), Key: "stop:" + stop.Profile,
			Fix: "Run /unpause when ready to resume held jobs, webhooks, and loops.",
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
