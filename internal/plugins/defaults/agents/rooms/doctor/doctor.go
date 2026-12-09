package doctor

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type checks struct {
	store *room.Store
	host  *runner.Runner
}

func Register(registry *doctor.Registry, store *room.Store, host *runner.Runner) {
	registry.Register(checks{store: store, host: host})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "rooms.members", Title: "Members of other icebaths", Area: doctor.AreaNetwork, Order: 70, Reach: doctor.Local, Run: c.members},
		{Name: "rooms.shares", Title: "Rooms shared with peers", Area: doctor.AreaNetwork, Order: 71, Reach: doctor.Local, Run: c.shares},
		{Name: "rooms.seats", Title: "Seats in rooms on other icebaths", Area: doctor.AreaNetwork, Order: 72, Reach: doctor.Local,
			Run: c.seats},
		{Name: "rooms.revokes", Title: "Seats to take back", Area: doctor.AreaNetwork, Order: 73, Reach: doctor.Local, Run: c.revokes},
	}
}

// Whether the rooms hosted here reach their members of other icebaths
func (c checks) members(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	authority, err := c.store.Authority(ctx)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	seated := 0
	for offset := 0; ; offset += room.PageLimit {
		listed, err := c.store.List(ctx, false, room.PageLimit, offset)
		if err != nil {
			return nil, err
		}
		for _, found := range listed {
			if found.Authority != authority {
				continue
			}
			links, err := c.store.Links(ctx, found.ID)
			if err != nil {
				return nil, err
			}
			for _, kept := range links {
				seated++
				member, _ := found.Member(kept.Member)
				switch kept.Status {
				case room.LinkUnavailable:
					out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("%s of %s can't be reached", member.Answers(),
						found.Name), Detail: kept.Error, Fix: "Check that the member's icebath is running and reachable at " + kept.URL + ".",
						Key: "unreachable." + found.ID + "." + kept.Member})
				case room.LinkReauthorize:
					out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("%s of %s has to be seated again", member.Answers(),
						found.Name), Detail: kept.Error, Fix: "Add its icebath as a peer in a profile here, with its key. The room seats it " +
						"again automatically at its next reply.", Key: "unseated." + found.ID + "." + kept.Member})
				}
			}
		}
		if len(listed) < room.PageLimit {
			break
		}
	}
	if seated > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: fmt.Sprintf("Every member of another icebath is reached (%d)", seated),
			Key: "reached"})
	}
	return out, nil
}

// Whether the last sync of every room shared with a peer went through
func (c checks) shares(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	shares, err := c.store.Shares(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, share := range shares {
		if share.Error == "" {
			continue
		}
		name := share.Room
		if found, err := c.store.Room(ctx, share.Room, true); err == nil {
			name = found.Name
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("The room %s does not sync with the peer %s", name,
			share.Peer), Detail: share.Error, Fix: "Check the peer with /peers check " + share.Peer + ", from the profile " + share.Profile + ".",
			Key: "sync." + share.Room + "." + share.Profile + "." + share.Peer})
	}
	if len(shares) > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: fmt.Sprintf("Every shared room syncs with its peers (%d)", len(shares)),
			Key: "synced"})
	}
	return out, nil
}

// Whether other icebaths can seat the profile in their rooms, once its public address is set
func (c checks) seats(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	authority, err := c.store.Authority(ctx)
	if err != nil {
		return nil, err
	}
	catalog := link.CatalogOf(c.host.Settings(cfg.Profile()), authority)
	switch catalog.Reason {
	case "":
		return []doctor.Finding{{Status: doctor.Good, Text: "Other icebaths can seat this profile in their rooms", Detail: catalog.URL,
			Key: "offered"}}, nil
	case link.NoAddress:
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Other icebaths can't seat this profile in their rooms", Detail: catalog.Reason,
		Fix: catalog.Unreachable(), Key: catalog.Reason}}, nil
}

// Whether seats the rooms of this icebath gave members of other icebaths still wait to be taken back: a grant revoke owed to the icebath
// of a member, or held for a room until it is disbanded. Nothing is found while none is
func (c checks) revokes(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	owes, err := c.store.OwesRevokes(ctx)
	if err != nil || !owes {
		return nil, err
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Seats this icebath gave members of other icebaths still wait to be taken back",
		Fix: "Keep icebath running. Each one is sent again until its member's icebath takes it or its grant runs out.", Key: "owed"}}, nil
}
