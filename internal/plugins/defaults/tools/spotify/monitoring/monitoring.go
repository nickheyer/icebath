package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type measures struct {
	config   *config.Config
	accounts *account.Accounts
}

// What Spotify measures of itself: the profiles signed in, and the calls of the Web API by how they ended, such as those Spotify limited
// or that found no device to play on
func Register(registry *monitoring.Registry, cfg *config.Config, accounts *account.Accounts) {
	registry.Register(measures{config: cfg, accounts: accounts})
}

func (m measures) Metrics() []monitoring.Metric {
	profiled := monitoring.Label{Name: "profile", Opaque: true}
	return []monitoring.Metric{
		{Name: "icebath.spotify.signed_in", About: "Whether each profile is signed in to Spotify", Unit: "1", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{profiled}, Read: func(context.Context) []monitoring.Point {
				names, err := profile.Names(m.config)
				if err != nil {
					return nil
				}
				var out []monitoring.Point
				for name, signed := range m.accounts.Signed(m.config, names) {
					value := 0.0
					if signed {
						value = 1
					}
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: value})
				}
				return out
			}},
		{Name: "icebath.spotify.calls", About: "Calls of the Spotify Web API, by how they ended", Unit: "{call}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profiled, {Name: "outcome", Values: account.Outcomes}}, Read: func(context.Context) []monitoring.Point {
				var out []monitoring.Point
				for _, tally := range m.accounts.Tallies() {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": tally.Profile, "outcome": tally.Outcome},
						Value: float64(tally.Calls)})
				}
				return out
			}},
	}
}
