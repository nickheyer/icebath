package status

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/peers"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	peers *peers.Peers
}

func Register(host *status.Status, pe *peers.Peers) {
	host.Register(report{peers: pe})
}

// The peers of the profile and the address others reach this icebath at: how many there are at every depth, each peer with where it is
// and its key in the full one, and whether each answers in the deep one
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	listed, err := r.peers.List(ask.Config)
	if err != nil {
		return []status.Section{{Name: status.Server, Rows: []status.Row{{Label: "Peers", Value: "Can't be read", Mark: status.Bad,
			Notes: []string{err.Error()}}}}}
	}
	row := status.Row{Label: "Peers", Value: strs.Count(len(listed), "peer"), Mark: status.Plain}
	if len(listed) == 0 {
		row.Value, row.Mark = "None", status.Off
	}
	rows := []status.Row{row}
	reached := strings.TrimSpace(ask.Config.GetString(serverconfig.PublicURL))
	public := status.Row{Label: "Public address", Value: reached, Mark: status.Good}
	if reached == "" {
		public.Value, public.Mark = "Not set, so other icebaths can't seat profiles of this one in their rooms", status.Off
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
			each.Notes = append(each.Notes, "No key is kept for it, so nothing reaches it. Give it the key of its profile on the Peers screen.")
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
				each.Rows = append(each.Rows, status.Row{Label: "Answers", Value: "in " + strs.Span(health.Took) + ", icebath " +
					strs.Filled(health.Version, "of an unknown version"), Mark: status.Good})
			}
		}
		rows[0].Rows = append(rows[0].Rows, each)
	}
	return []status.Section{{Name: status.Server, Rows: rows}}
}
