package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/state"
)

type checks struct {
	state *state.State
}

// Whether the windows of a profile reach the server it is set to use unencrypted, the password of that server with them
func Register(host *security.Security, st *state.State) {
	host.Register(checks{state: st})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "state.backend", Title: "The server windows use", Run: c.backend}}
}

// Whether the server the profile is set to use is on another computer and reached over plain HTTP
func (c checks) backend(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	backend, err := c.state.Backend(cfg.Profile())
	if err != nil {
		return nil, err
	}
	if backend == "" || !security.Cleartext(backend) {
		return nil, nil
	}
	shown := state.Address(backend)
	return []security.Finding{{Severity: security.High, Title: "The profile reaches its server over plain HTTP on another computer",
		About: "Windows of the profile " + cfg.Profile() + " reach the server at " + shown + " unencrypted, so the password of that server " +
			"and everything the windows send and read cross the network where others on it can read them.",
		Fix: "Reach that server through an SSH tunnel to its 127.0.0.1 address, or through a proxy that adds HTTPS, and set the address " +
			"it gets in /server."}}, nil
}
