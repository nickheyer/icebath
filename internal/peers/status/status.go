package status

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/peers"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	peers *peers.Peers
}

func Register(host *status.Status, pe *peers.Peers) {
	host.Register(report{peers: pe})
}

// Sections reports configured peers, public URL status, and optional deep health checks.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	listed, err := r.peers.List(ask.Config)
	if err != nil {
		return []status.Section{{Name: status.Server, Rows: []status.Row{{Label: "Peers", Value: "Unavailable", Mark: status.Bad,
			Notes: []string{err.Error()}}}}}
	}
	row := status.Row{Label: "Peers", Value: strs.Count(len(listed), "peer"), Mark: status.Plain}
	if len(listed) == 0 {
		row.Mark = status.Off
	}
	rows := []status.Row{row}
	reached := strings.TrimSpace(ask.Config.GetString(serverconfig.PublicURL))
	public := status.Row{Label: "Public address", Value: reached, Mark: status.Good}
	if reached == "" {
		public.Value, public.Mark = "Not set (required for remote peers to add profiles to rooms)", status.Off
	}
	rows = append(rows, public)
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Server, Rows: rows}}
	}
	for _, peer := range listed {
		each := status.Row{Label: peer.Name, Value: peer.URL, Mark: status.Good}
		if peer.Profile != "" {
			each.Value += ", profile " + peer.Profile
		}
		if peer.Keyed {
			each.Rows = append(each.Rows, status.Row{Label: "Key", Value: "in .env as " + peers.KeyVariable(peer.Name),
				Secret: ask.Config.Getenv(peers.KeyVariable(peer.Name))})
		} else {
			each.Mark = status.Warn
			each.Notes = append(each.Notes, "Missing API key. Save it with /peers set "+peer.Name+" --key <key> in your icebath client, "+
				"or add "+peers.KeyVariable(peer.Name)+" to the profile's .env file.")
		}
		if needs := r.peers.Needs(ask.Config, peer.Name); len(needs) > 0 {
			each.Notes = append(each.Notes, strs.Full("Used by "+strs.And(needs)))
		}
		if ask.Depth == status.Deep && peer.Keyed {
			if health, err := r.peers.Check(ctx, ask.Config, peer.Name); err != nil {
				each.Mark, each.Notes = status.Bad, append(each.Notes, strs.Full(err.Error()))
			} else if health.Problem != "" {
				each.Mark, each.Notes = status.Bad, append(each.Notes, health.Problem)
			} else {
				each.Rows = append(each.Rows, status.Row{Label: "Responded", Value: "in " + strs.Span(health.Took) + ", icebath " +
					strs.Filled(health.Version, "unknown version"), Mark: status.Good})
			}
		}
		rows[0].Rows = append(rows[0].Rows, each)
	}
	return []status.Section{{Name: status.Server, Rows: rows}}
}
