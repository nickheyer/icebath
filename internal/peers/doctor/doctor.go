package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/peers"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

type checks struct {
	peers *peers.Peers
}

func Register(host *doctor.Doctor, pe *peers.Peers) {
	host.Register(checks{peers: pe})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "peers.registry", Title: "Peers", Area: doctor.AreaNetwork, Order: 60, Reach: doctor.Local, Run: c.registry},
		{Name: "peers.reach", Title: "Peers answering", Area: doctor.AreaNetwork, Order: 61, Reach: doctor.Online, Run: c.reach},
		{Name: "peers.public", Title: "Public address", Area: doctor.AreaNetwork, Order: 62, Reach: doctor.Local, Run: c.public},
	}
}

// Whether every peer of the profile has an address and a key kept
func (c checks) registry(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	listed, err := c.peers.List(cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, peer := range listed {
		if _, err := peers.Address(peer.URL); err != nil {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The peer " + peer.Name + " has no address that can be reached",
				Detail: doctor.Said(err), Fix: "Give it the address of its server in /peers set " + peer.Name + " --address.",
				Key: "address." + peer.Name})
		}
		if !peer.Keyed {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "No key is kept for the peer " + peer.Name,
				Detail: peers.KeyVariable(peer.Name), Fix: "Give it the key of its profile on the Peers screen, or put it in the .env of " +
					"the profile as " + peers.KeyVariable(peer.Name) + ".", Key: "key." + peer.Name})
		}
	}
	if len(listed) > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: fmt.Sprintf("Every peer of the profile has an address and a key (%d)",
			len(listed)), Key: "kept"})
	}
	return out, nil
}

// Whether every peer of the profile answers and takes the key kept for it
func (c checks) reach(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	listed, err := c.peers.List(cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, peer := range listed {
		if !peer.Keyed || peer.URL == "" {
			continue
		}
		health, err := c.peers.Check(ctx, cfg, peer.Name)
		switch {
		case err != nil:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The peer " + peer.Name + " could not be asked", Detail: doctor.Said(err),
				Key: "asked." + peer.Name})
		case health.Problem != "":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The peer " + peer.Name + " does not answer as it should",
				Detail: health.Problem, Fix: "Check that its server runs and that the address and key kept for it are its own.",
				Key: "reach." + peer.Name})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "The peer " + peer.Name + " answers and takes its key",
				Detail: strings.TrimSpace("icebath " + health.Version), Key: "reach." + peer.Name})
		}
	}
	return out, nil
}

// Whether the address other icebaths reach this one at is one they can use: https, or http on this computer
func (c checks) public(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	address := strings.TrimSpace(cfg.GetString(serverconfig.PublicURL))
	if address == "" {
		return nil, nil
	}
	checked, err := peers.Address(address)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The public address of the server is no address", Detail: doctor.Said(err),
			Fix: "Set Public address in /settings server to the address other icebaths reach this server at.", Key: "shape"}}, nil
	}
	if strings.HasPrefix(checked, "http://") {
		host := strings.TrimPrefix(checked, "http://")
		host, _, _ = strings.Cut(host, "/")
		if hostname, _, found := strings.Cut(host, ":"); found && !strings.HasPrefix(host, "[") {
			host = hostname
		}
		if !httpx.Loopback(host) {
			return []doctor.Finding{{Status: doctor.Warn, Text: "The public address of the server is plain http off this computer",
				Detail: checked, Fix: "Serve it over https, as other icebaths take a room member only over https unless it is on their " +
					"own computer.", Key: "plain"}}, nil
		}
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Other icebaths reach this one at its public address", Detail: checked,
		Key: "set"}}, nil
}
