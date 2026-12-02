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

// Registers the check of the server the apps of the profile run on
func Register(host *doctor.Doctor, st *state.State) {
	host.Register(checks{state: st})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "state.server", Title: "Server of the apps", Area: doctor.AreaNetwork, Order: 10, Reach: doctor.Online,
		Run: c.server}}
}

// Whether the server the apps of the profile are set to run on answers and takes its password, for a profile set to run on another
// icebath's
func (c checks) server(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	backend, err := c.state.Backend(cfg.Profile())
	if err != nil || backend == "" {
		return nil, err
	}
	if err := c.state.Answers(ctx, cfg, backend); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The server the apps of this profile run on does not answer", Detail: doctor.Said(err),
			Key: "unreached", Fix: "Start icebath server on that computer, or change the server in /server."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The server the apps run on answers", Detail: state.Address(backend)}}, nil
}
