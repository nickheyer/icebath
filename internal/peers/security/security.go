package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/security"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
)

type checks struct {
	peers *peers.Peers
}

func Register(host *security.Security, pe *peers.Peers) {
	host.Register(checks{peers: pe})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "peers.urls", Title: "Peer connections", Run: c.urls},
		{Name: "peers.public", Title: "Public peer URL", Run: public},
	}
}

// The peers of the profile reached over plain http on another computer, whose key every request carries in clear
func (c checks) urls(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	listed, err := c.peers.List(cfg)
	if err != nil {
		return nil, err
	}
	var out []security.Finding
	for _, peer := range listed {
		if !security.Cleartext(peer.URL) || !peer.Keyed {
			continue
		}
		out = append(out, security.Finding{Key: peer.Name, Severity: security.High,
			Title: "Peer " + peer.Name + " uses an unencrypted HTTP connection",
			About: "Requests expose the peer's key to anyone who can intercept network traffic. They could use it to run the remote agent as you.",
			Fix:   "Enable HTTPS on the peer, then update it with /peers set " + peer.Name + " --address."})
	}
	return out, nil
}

// The address the profile tells other icebaths to reach it at, when it is plain http on another computer: the grants of the seats of
// its profiles in their rooms would travel in clear over it
func public(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	address := strings.TrimSpace(cfg.GetString(serverconfig.PublicURL))
	if address == "" || !security.Cleartext(address) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "The public peer URL uses unencrypted HTTP",
		About: "Room access grants would travel unencrypted and could be intercepted. Room sharing requires a secure URL.",
		Fix:   "Enable HTTPS, then set the public URL in /settings server."}}, nil
}
