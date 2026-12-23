package slash

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	doctorserver "github.com/lotekrelay/icebath/v2/internal/doctor/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
)

type commands struct {
	verbs *doctorserver.Verbs
}

func Register(registry *slash.Slash, verbs *doctorserver.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "doctor", UiAction: slash.OpenView("doctor"), Usage: doctorserver.Usage,
		Help: "Diagnose this icebath installation and apply supported repairs", Run: c.doctor}}
}

// doctor executes /doctor for the profile an "@profile" prefix names when the connection reaches it, or for the session's profile, and
// returns formatted output without refusal styling.
func (c commands) doctor(ctx context.Context, call *slash.Call) (string, error) {
	cfg, argument := call.Config, call.Argument
	if named, rest := profile.Split(argument); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, argument = reached, rest
	}
	return slash.Answered(c.verbs.Run(ctx, cfg, argument))
}
