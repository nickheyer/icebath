package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/state"
)

type checks struct {
	state *state.State
}

// Register adds the remote server connectivity check.
func Register(host *doctor.Doctor, st *state.State) {
	host.Register(checks{state: st})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "state.server", Title: "Server", Area: doctor.AreaNetwork, Order: 10, Reach: doctor.Online, Run: c.server}}
}

// server checks whether the profile's configured remote server is reachable and accepts its credentials.
func (c checks) server(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	backend, err := c.state.Backend(cfg.Profile())
	if err != nil || backend == "" {
		return nil, err
	}
	if err := c.state.Answers(ctx, cfg, backend); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The server for this profile is unreachable", Detail: doctor.Said(err),
			Key: "unreached", Fix: "Start the server on that computer, or change the server in /server."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The server for this profile responds", Detail: state.Address(backend)}}, nil
}
