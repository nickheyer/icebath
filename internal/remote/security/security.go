package security

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	remote *remote.Remote
}

// Register adds the security check for a profile whose clients reach their saved server over plain HTTP.
func Register(host *security.Security, rm *remote.Remote) {
	host.Register(checks{remote: rm})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "remote.cleartext", Title: "Remote server connection", Run: c.cleartext}}
}

// cleartext flags a profile whose clients on this computer connect to a server on another computer over unencrypted HTTP.
func (c checks) cleartext(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	saved, err := c.remote.Saved(cfg.Profile())
	if err != nil {
		return nil, err
	}
	if saved == "" || !security.Cleartext(saved) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: "Profile connects to a remote server over plain HTTP",
		About: "The clients of profile " + cfg.Profile() + " on this computer connect to " + remote.Address(saved) + " without encryption, " +
			"which exposes the server password and all traffic in plain text.",
		Fix: "Reach that server through an SSH tunnel to 127.0.0.1 or through an HTTPS reverse proxy, and save that address with " +
			"/server connect."}}, nil
}
