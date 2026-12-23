package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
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

// registry checks that every configured peer has a valid URL and API key.
func (c checks) registry(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	listed, err := c.peers.List(cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, peer := range listed {
		if _, err := peers.Address(peer.URL); err != nil {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Peer " + peer.Name + " has an invalid URL",
				Detail: doctor.Said(err), Fix: "Set its server URL with /peers set " + peer.Name + " --address.",
				Key: "address." + peer.Name})
		}
		if !peer.Keyed {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Peer " + peer.Name + " is missing an API key",
				Detail: peers.KeyVariable(peer.Name), Fix: "Save its profile key with /peers set " + peer.Name + " --key <key> in your " +
					"icebath client, or add " + peers.KeyVariable(peer.Name) + " to the profile's .env file.", Key: "key." + peer.Name})
		}
	}
	if len(listed) > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: fmt.Sprintf("All configured peers have valid URLs and keys (%d)",
			len(listed)), Key: "kept"})
	}
	return out, nil
}

// reach checks connectivity and authentication for each configured peer.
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Could not reach peer " + peer.Name, Detail: doctor.Said(err),
				Key: "asked." + peer.Name})
		case health.Problem != "":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Peer " + peer.Name + " check failed",
				Detail: health.Problem, Fix: "Verify the remote server is running and the configured URL and key are correct.",
				Key: "reach." + peer.Name})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "Peer " + peer.Name + " is reachable and authenticated",
				Detail: strings.TrimSpace("icebath " + health.Version), Key: "reach." + peer.Name})
		}
	}
	return out, nil
}

// public validates the server's public URL for remote peers.
func (c checks) public(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	address := strings.TrimSpace(cfg.GetString(serverconfig.PublicURL))
	if address == "" {
		return nil, nil
	}
	checked, err := peers.Address(address)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Server public URL is invalid", Detail: doctor.Said(err),
			Fix: "Set Public address in /settings server to the external URL for this server.", Key: "shape"}}, nil
	}
	if strings.HasPrefix(checked, "http://") {
		host := strings.TrimPrefix(checked, "http://")
		host, _, _ = strings.Cut(host, "/")
		if hostname, _, found := strings.Cut(host, ":"); found && !strings.HasPrefix(host, "[") {
			host = hostname
		}
		if !httpx.Loopback(host) {
			return []doctor.Finding{{Status: doctor.Warn, Text: "Server public URL uses unencrypted HTTP for a remote host",
				Detail: checked, Fix: "Serve over HTTPS because remote peers require HTTPS for room sharing.", Key: "plain"}}, nil
		}
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Server public URL is valid", Detail: checked,
		Key: "set"}}, nil
}
