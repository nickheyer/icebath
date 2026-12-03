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
	return []slash.Command{{Name: "doctor", Usage: doctorserver.Usage,
		Help: "Check this install of icebath, say what is wrong and repair what can be repaired", Run: c.doctor}}
}

// Runs the words after /doctor on the profile of the session they were typed in. Words not understood answer with what they take, which
// the session shows as it is rather than under the mark of a refusal
func (c commands) doctor(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, call.Config, call.Argument))
}
