package status

import (
	"cmp"
	"context"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	store *room.Store
}

func Register(registry *status.Registry, store *room.Store) {
	registry.Register(report{store: store})
}

// Sections returns room hosting, sharing, replica, and remote membership status rows.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	return []status.Section{
		{Name: status.Sessions, Rows: []status.Row{r.rooms(ctx, ask)}},
		{Name: status.Server, Rows: r.shared(ctx, ask)},
	}
}

// unread returns an error status row when room data fails to load.
func unread(label string, err error) status.Row {
	return status.Row{Label: label, Value: "Could not load", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}}
}

// rooms summarizes locally hosted rooms and remote member link health.
func (r report) rooms(ctx context.Context, ask status.Ask) status.Row {
	authority, err := r.store.Authority(ctx)
	if err != nil {
		return unread("Rooms", err)
	}
	var hosted []room.Room
	for offset := 0; ; offset += room.PageLimit {
		listed, err := r.store.List(ctx, false, room.PageLimit, offset)
		if err != nil {
			return unread("Rooms", err)
		}
		for _, found := range listed {
			if found.Authority == authority {
				hosted = append(hosted, found)
			}
		}
		if len(listed) < room.PageLimit {
			break
		}
	}
	row := status.Row{Label: "Rooms", Value: strs.Count(len(hosted), "room") + " hosted here", Mark: status.Good}
	if len(hosted) == 0 {
		row.Mark = status.Off
		return row
	}
	remote, broken := 0, 0
	var items []status.Row
	for _, found := range hosted {
		links, err := r.store.Links(ctx, found.ID)
		if err != nil {
			items = append(items, unread(found.Name, err))
			continue
		}
		reach := map[string]room.Link{}
		for _, kept := range links {
			reach[kept.Member] = kept
		}
		item := status.Row{Label: found.Name, Value: strs.Count(len(found.Members), "member"), Mark: status.Good}
		for _, member := range found.Members {
			seat := status.Row{Label: cmp.Or(member.Name, member.Handle, member.ID), Value: "profile " + member.Profile}
			if member.Peer != nil {
				remote++
				seat.Value = member.Answers()
				kept, ok := reach[member.ID]
				switch {
				case !ok:
					seat.Value += ", will re-authorize on next reply"
				case kept.Status == room.LinkUnavailable:
					broken++
					seat.Mark, item.Mark = status.Warn, status.Warn
					seat.Value += ", unreachable"
					seat.Notes = []string{strs.Full(kept.Error)}
				case kept.Status == room.LinkReauthorize:
					broken++
					seat.Mark, item.Mark = status.Warn, status.Warn
					seat.Value += ", needs re-authorization"
					seat.Notes = []string{strs.Full(kept.Error)}
				default:
					seat.Value += ", reachable at " + kept.URL
				}
			}
			item.Rows = append(item.Rows, seat)
		}
		items = append(items, item)
	}
	if remote > 0 {
		row.Value += ", " + strs.Count(remote, "remote member")
	}
	if broken > 0 {
		row.Value += ", " + strs.Count(broken, "unreachable")
		row.Mark = status.Warn
	}
	if ask.Depth != status.Brief {
		row.Rows = items
	}
	return row
}

// shared summarizes outbound shares, local replicas, and guest memberships on remote instances.
func (r report) shared(ctx context.Context, ask status.Ask) []status.Row {
	shares, err := r.store.Shares(ctx, "")
	if err != nil {
		return []status.Row{unread("Shared rooms", err)}
	}
	replicas, err := r.store.Replicas(ctx, false)
	if err != nil {
		return []status.Row{unread("Remote rooms", err)}
	}
	guests, err := r.store.Guests(ctx)
	if err != nil {
		return []status.Row{unread("Remote memberships", err)}
	}
	shared := status.Row{Label: "Shared rooms", Value: strs.Count(len(shares), "share"), Mark: status.Good}
	kept := status.Row{Label: "Remote rooms", Value: strs.Count(len(replicas), "room") + " replicated locally", Mark: status.Good}
	seated := status.Row{Label: "Remote memberships", Value: strs.Count(len(guests), "seat"), Mark: status.Good}
	for _, each := range []struct {
		row   *status.Row
		count int
	}{{&shared, len(shares)}, {&kept, len(replicas)}, {&seated, len(guests)}} {
		if each.count == 0 {
			each.row.Mark = status.Off
		}
	}
	failing := 0
	for _, share := range shares {
		if share.Error != "" {
			failing++
		}
	}
	if failing > 0 {
		shared.Value += ", " + strs.Count(failing, "failing")
		shared.Mark = status.Warn
	}
	if ask.Depth == status.Brief {
		return []status.Row{shared, kept, seated}
	}
	for _, share := range shares {
		name := share.Room
		if found, err := r.store.Room(ctx, share.Room, true); err == nil {
			name = found.Name
		}
		row := status.Row{Label: name, Value: "with " + share.Peer + " via " + share.Profile, Mark: status.Good}
		switch {
		case share.Removing:
			row.Value, row.Mark = row.Value+", being unshared", status.Off
		case share.Error != "":
			row.Mark, row.Notes = status.Warn, []string{strs.Full(share.Error)}
		}
		shared.Rows = append(shared.Rows, row)
	}
	for _, copied := range replicas {
		kept.Rows = append(kept.Rows, status.Row{Label: copied.Room.Name, Value: "from " + copied.Label + ", " +
			strs.Count(int(copied.Room.Latest), "event") + " of " + strs.Count(int(copied.Known), "event")})
	}
	for _, guest := range guests {
		seated.Rows = append(seated.Rows, status.Row{Label: guest.Profile, Value: "in " + guest.Room + " on " + guest.Authority})
	}
	return []status.Row{shared, kept, seated}
}
