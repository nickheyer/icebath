package slash

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	doctorserver "github.com/nickheyer/icebath/v2/internal/doctor/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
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

// doctor executes /doctor for the active session profile and returns formatted output without refusal styling.
func (c commands) doctor(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, call.Config, call.Argument))
}
