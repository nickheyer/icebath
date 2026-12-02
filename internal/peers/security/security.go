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
		{Name: "peers.urls", Title: "How the peers are reached", Run: c.urls},
		{Name: "peers.public", Title: "How other icebaths reach this one", Run: public},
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
			Title: "The peer " + peer.Name + " is reached over plain HTTP on another computer",
			About: "Every request to it carries its key in clear, so anyone on the network between the two computers can read the key and " +
				"have the agent of that profile there run as you.",
			Fix: "Serve that icebath over https, then give its https address in /peers set " + peer.Name + " --address."})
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
	return []security.Finding{{Severity: security.Medium, Title: "Other icebaths are told to reach this one over plain HTTP",
		About: "The grants that let another icebath have your profiles answer in its rooms would travel in clear, so anyone on the " +
			"network between them could take one. Icebaths refuse such an address for rooms.",
		Fix: "Serve this icebath over https, then set that address as Public address in /settings server."}}, nil
}
