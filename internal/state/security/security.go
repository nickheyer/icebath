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

// Register adds the security check for cleartext remote server connections.
func Register(host *security.Security, st *state.State) {
	host.Register(checks{state: st})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "state.backend", Title: "Remote server connection", Run: c.backend}}
}

// backend flags profiles connecting to a non-local server over unencrypted HTTP.
func (c checks) backend(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	backend, err := c.state.Backend(cfg.Profile())
	if err != nil {
		return nil, err
	}
	if backend == "" || !security.Cleartext(backend) {
		return nil, nil
	}
	shown := state.Address(backend)
	return []security.Finding{{Severity: security.High, Title: "Profile connects to a remote server over plain HTTP",
		About: "Terminals for profile " + cfg.Profile() + " connect to " + shown + " without encryption, exposing the server password " +
			"and all traffic in plain text.",
		Fix: "Connect over an SSH tunnel to 127.0.0.1 or through an HTTPS reverse proxy, and update the address in /server."}}, nil
}
