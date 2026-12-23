package doctor

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	pauseconfig "github.com/lotekrelay/icebath/v2/internal/pause/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
				if err := lifting(ctx, cfg); err != nil {
					return "", err
				}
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

// lifting refuses lifting the emergency stop through /doctor fix and DoctorService.Run to whoever /unpause and PauseService.Unpause
// refuse it: a sender who may not lower a protection (tools.GuardOf), a chat sender (tools.AuthorOf) while the profile keeps the stop
// from chat apps, and a client the server holds to CanLower that nothing proves is the user, who waits for /confirm (server.Demand).
func lifting(ctx context.Context, cfg *config.Config) error {
	switch {
	case tools.GuardOf(ctx) != "":
		return errors.New("Lifting the emergency stop lowers a protection, so it was not done. " + tools.GuardOf(ctx))
	case tools.AuthorOf(ctx) != (tools.Author{}) && !cfg.GetBool(pauseconfig.Chats):
		return errors.New("Emergency stop cannot be used from chat in this profile. Run /unpause from your icebath client.")
	}
	return server.Demand(ctx, server.CanLower, "Lifting the emergency stop")
}
