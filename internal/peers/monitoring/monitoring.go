package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type measures struct {
	config *config.Config
	peers  *peers.Peers
}

// What the peers measure: the other icebaths each profile reaches, and those of them it keeps a key for
func Register(host *monitoring.Monitoring, cfg *config.Config, pe *peers.Peers) {
	host.Register(measures{config: cfg, peers: pe})
}

// The peers of every profile, by profile, read once for every measure of a collection
func (m measures) listed(ctx context.Context) map[string][]peers.Peer {
	return monitoring.Shared(ctx, "peers.listed", func() map[string][]peers.Peer {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		out := map[string][]peers.Peer{}
		for _, name := range names {
			if listed, err := m.peers.List(m.config.In(name)); err == nil {
				out[name] = listed
			}
		}
		return out
	})
}

func (m measures) Metrics() []monitoring.Metric {
	profiled := []monitoring.Label{{Name: "profile", Opaque: true}}
	count := func(keyed bool) func(ctx context.Context) []monitoring.Point {
		return func(ctx context.Context) []monitoring.Point {
			var out []monitoring.Point
			for name, listed := range m.listed(ctx) {
				n := 0
				for _, peer := range listed {
					if !keyed || peer.Keyed {
						n++
					}
				}
				out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(n)})
			}
			return out
		}
	}
	return []monitoring.Metric{
		{Name: "icebath.peers", About: "Other icebaths each profile reaches", Unit: "{peer}", Kind: monitoring.Gauge, Labels: profiled,
			Read: count(false)},
		{Name: "icebath.peers.keyed", About: "Other icebaths each profile keeps a key for", Unit: "{peer}", Kind: monitoring.Gauge,
			Labels: profiled, Read: count(true)},
	}
}
