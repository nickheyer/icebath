package server

import (
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Tells the peers of the profile, and those the room named is shared with
func (v *Verbs) peered(c *call) (string, error) {
	id := ""
	if len(c.Words) > 0 {
		found, err := v.target(c, true)
		if err != nil {
			return "", err
		}
		id = found.ID
	}
	listed, shares, reached, err := v.Peers(c.ctx, c.from, id)
	if err != nil {
		return "", err
	}
	var lines []string
	if len(listed) == 0 {
		lines = append(lines, "No peers yet. /peers add names one.")
	} else {
		lines = append(lines, "**Peers**")
		for _, peer := range listed {
			line := "• " + peer.Name + " " + peer.URL
			if peer.Profile != "" {
				line += " (profile " + peer.Profile + ")"
			}
			if !peer.Keyed {
				line += " — no key kept"
			}
			lines = append(lines, line)
		}
	}
	if id != "" {
		if len(shares) == 0 {
			lines = append(lines, "", "The room is shared with no peer.")
		} else {
			lines = append(lines, "", "**Shared with**")
			for _, share := range shares {
				lines = append(lines, "• "+shared(share))
			}
		}
	}
	if reached == "" {
		lines = append(lines, "", "Other icebaths can't seat your profiles in their rooms until Public address in /settings server is set.")
	}
	return strings.Join(lines, "\n"), nil
}

// A share as one line: the peer, how far it is synced, and what went wrong last
func shared(share room.Share) string {
	line := share.Peer + " of " + share.Profile
	switch {
	case share.Removing:
		line += ", being removed"
	case share.Synced.IsZero():
		line += ", not synced yet"
	default:
		line += fmt.Sprintf(", synced to event %d %s", share.Pushed, when(share.Synced))
	}
	if share.Error != "" {
		line += " — " + share.Error
	}
	return line
}

// The room and the peer the words name, in that order
func (v *Verbs) roomAndPeer(c *call) (room.Room, string, error) {
	if len(c.Words) < 2 {
		return room.Room{}, "", c.Wrong("Name the room, then the peer.")
	}
	found, err := v.pick(c.ctx, strings.Join(c.Words[:len(c.Words)-1], " "), false)
	return found, c.Words[len(c.Words)-1], err
}

// Shares the room with the peer
func (v *Verbs) shared(c *call) (string, error) {
	found, peer, err := v.roomAndPeer(c)
	if err != nil {
		return "", err
	}
	share, err := v.Share(c.ctx, c.from, found.ID, peer)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Shared %s with %s. Its people read the room and take part from the next sync.", found.Name, share.Peer), nil
}

// Stops sharing the room with the peer
func (v *Verbs) unshared(c *call) (string, error) {
	found, peer, err := v.roomAndPeer(c)
	if err != nil {
		return "", err
	}
	share, err := v.Unshare(c.ctx, c.from, found.ID, peer)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s is no longer shared with %s, which drops its copy at the next sync.", found.Name, share.Peer), nil
}

// Tells how the copy of the room named is synced and what waits for its home
func (v *Verbs) copied(c *call) (string, error) {
	found, err := v.target(c, true)
	if err != nil {
		return "", err
	}
	state, ops, err := v.ReplicaState(c.ctx, c.from, found.ID)
	if err != nil {
		return "", err
	}
	copied := state.Replica
	lines := []string{fmt.Sprintf("**%s** is hosted by %s and shared with your profile %s.", copied.Room.Name, copied.Label, copied.Profile),
		fmt.Sprintf("Events kept here: %d of %d, synced %s.", copied.Room.Latest, copied.Known, when(copied.Synced))}
	if !copied.Room.Live() {
		lines = append(lines, "It was disbanded at its home "+when(copied.Room.Disbanded)+".")
	}
	waiting, refused := 0, []string{}
	for _, op := range ops {
		if op.Acked {
			refused = append(refused, "• "+op.Op+": "+op.Error)
			continue
		}
		waiting++
	}
	if waiting > 0 {
		lines = append(lines, strs.Count(waiting, "change")+" wait for its home to take them.")
	}
	if len(refused) > 0 {
		lines = append(lines, "Its home refused:")
		lines = append(lines, refused...)
	}
	if copied.Work != nil && len(copied.Work.Tasks) > 0 {
		lines = append(lines, fmt.Sprintf("Its home was working on %s as it last told.", strs.Count(len(copied.Work.Tasks), "reply")))
	}
	return strings.Join(lines, "\n"), nil
}

// Continues the copy of the room named here, as its host
func (v *Verbs) promoted(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Name the room another icebath shares with you, then why it goes on here if you like.")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	promoted, err := v.Promote(c.ctx, c.from, found.ID, c.Text(1))
	if err != nil {
		return "", err
	}
	said := fmt.Sprintf("%s goes on here now, at epoch %d. Its home gives it up as it learns of it.", promoted.Room.Name, promoted.Room.Epoch)
	if promoted.Applied > 0 {
		said += " " + strs.Count(promoted.Applied, "change") + " queued for the home were made here."
	}
	if len(promoted.Failed) > 0 {
		said += " These were not: " + strings.Join(promoted.Failed, "; ")
	}
	return said, nil
}

// Tells who hosted the room named, and what each host was doing in it
func (v *Verbs) worked(c *call) (string, error) {
	found, err := v.target(c, true)
	if err != nil {
		return "", err
	}
	spans, records, err := v.Work(c.ctx, c.from, found.ID)
	if err != nil {
		return "", err
	}
	lines := []string{"**Hosts of " + found.Name + "**"}
	for _, span := range spans {
		lines = append(lines, fmt.Sprintf("• %s at epoch %d, from event %d", span.Authority, span.Epoch, span.From))
	}
	for _, record := range records {
		lines = append(lines, "", fmt.Sprintf("**Work of %s at epoch %d**, as of event %d %s", record.Authority, record.Epoch, record.Through,
			when(record.Captured)))
		if record.Partial != "" {
			lines = append(lines, "Too much was going on to tell it whole.")
		}
		for _, task := range record.Tasks {
			lines = append(lines, fmt.Sprintf("• %s: %s, try %d", task.Answers, task.Status, task.Generation))
		}
		for _, run := range record.Runs {
			lines = append(lines, fmt.Sprintf("• run %s of %s at %s, try %d", run.Run, run.Profile, run.Installation, run.Generation))
		}
		if record.Stop.Seq > 0 {
			lines = append(lines, fmt.Sprintf("Stopped last at event %d.", record.Stop.Seq))
		}
	}
	return strings.Join(lines, "\n"), nil
}
