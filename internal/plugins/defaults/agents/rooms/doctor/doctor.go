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
		{Name: "rooms.members", Title: "Remote room members", Area: doctor.AreaNetwork, Order: 70, Reach: doctor.Local, Run: c.members},
		{Name: "rooms.shares", Title: "Rooms shared with peers", Area: doctor.AreaNetwork, Order: 71, Reach: doctor.Local, Run: c.shares},
		{Name: "rooms.seats", Title: "Seats in remote rooms", Area: doctor.AreaNetwork, Order: 72, Reach: doctor.Local,
			Run: c.seats},
		{Name: "rooms.revokes", Title: "Pending grant revocations", Area: doctor.AreaNetwork, Order: 73, Reach: doctor.Local, Run: c.revokes},
	}
}

// Checks whether locally hosted rooms can reach their remote peer members.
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
					out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("%s in %s is unreachable", member.Answers(),
						found.Name), Detail: kept.Error, Fix: "Check that the member's icebath is running and reachable at " + kept.URL + ".",
						Key: "unreachable." + found.ID + "." + kept.Member})
				case room.LinkReauthorize:
					out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("%s in %s needs re-authorization", member.Answers(),
						found.Name), Detail: kept.Error, Fix: "Add its icebath as a peer in a local profile with its key. The room will " +
						"re-add it automatically on the next reply.", Key: "unseated." + found.ID + "." + kept.Member})
				}
			}
		}
		if len(listed) < room.PageLimit {
			break
		}
	}
	if seated > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: fmt.Sprintf("All remote room members are reachable (%d)", seated),
			Key: "reached"})
	}
	return out, nil
}

// Checks whether shared rooms are syncing cleanly with their peers.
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
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("Room %s is not syncing with peer %s", name,
			share.Peer), Detail: share.Error, Fix: "Check the peer with /peers check " + share.Peer + " from profile " + share.Profile + ".",
			Key: "sync." + share.Room + "." + share.Profile + "." + share.Peer})
	}
	if len(shares) > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: fmt.Sprintf("All shared rooms are syncing with peers (%d)", len(shares)),
			Key: "synced"})
	}
	return out, nil
}

// Checks whether remote icebaths can seat this profile in their rooms once a public address is configured.
func (c checks) seats(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	authority, err := c.store.Authority(ctx)
	if err != nil {
		return nil, err
	}
	catalog := link.CatalogOf(c.host.Settings(cfg.Profile()), authority)
	switch catalog.Reason {
	case "":
		return []doctor.Finding{{Status: doctor.Good, Text: "Remote icebaths can seat this profile in rooms", Detail: catalog.URL,
			Key: "offered"}}, nil
	case link.NoAddress:
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Remote icebaths cannot seat this profile in rooms", Detail: catalog.Reason,
		Fix: catalog.Unreachable(), Key: catalog.Reason}}, nil
}

// Checks whether any remote member seat grant revocations are still queued for delivery.
func (c checks) revokes(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	owes, err := c.store.OwesRevokes(ctx)
	if err != nil || !owes {
		return nil, err
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Remote room member grant revocations are still pending",
		Fix: "Keep icebath running. Each revocation retries until the member's icebath accepts it or the grant expires.", Key: "owed"}}, nil
}
