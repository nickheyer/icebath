package server

import (
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// peered formats /rooms peers output.
func (v *Verbs) peered(c *call) (string, error) {
	id := ""
	if len(c.Words) > 0 {
		found, err := v.target(c, true)
		if err != nil {
			return "", err
		}
		id = found.ID
	}
	listed, shares, _, err := v.Peers(c.ctx, c.from, id)
	if err != nil {
		return "", err
	}
	var lines []string
	if len(listed) == 0 {
		lines = append(lines, "No peers yet.")
	} else {
		lines = append(lines, "**Peers**")
		for _, peer := range listed {
			line := "• " + peer.Name + " " + peer.URL
			if peer.Profile != "" {
				line += " (profile " + peer.Profile + ")"
			}
			if !peer.Keyed {
				line += " (no key stored)"
			}
			lines = append(lines, line)
		}
	}
	if id != "" {
		if len(shares) == 0 {
			lines = append(lines, "", "The room is not shared with any peer.")
		} else {
			lines = append(lines, "", "**Shared with**")
			for _, share := range shares {
				lines = append(lines, "• "+shared(share))
			}
		}
	}
	authority, err := v.store.Authority(c.ctx)
	if err != nil {
		return "", err
	}
	if told := link.CatalogOf(v.config.In(c.from.Profile), authority).Advice(); told != "" {
		lines = append(lines, "", told)
	}
	return strings.Join(lines, "\n"), nil
}

// shared formats one room share summary line.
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
		line += ": " + share.Error
	}
	return line
}

// roomAndPeer parses the room and peer arguments for share/unshare commands.
func (v *Verbs) roomAndPeer(c *call) (room.Room, string, error) {
	if len(c.Words) < 2 {
		return room.Room{}, "", c.Wrong("Specify the room followed by the peer.")
	}
	found, err := v.pick(c.ctx, strings.Join(c.Words[:len(c.Words)-1], " "), false)
	return found, c.Words[len(c.Words)-1], err
}

// shared handles /rooms share.
func (v *Verbs) shared(c *call) (string, error) {
	found, peer, err := v.roomAndPeer(c)
	if err != nil {
		return "", err
	}
	share, err := v.Share(c.ctx, c.from, found.ID, peer)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Shared %s with %s. Peer users can view and participate after the next sync.", found.Name, share.Peer), nil
}

// unshared handles /rooms unshare.
func (v *Verbs) unshared(c *call) (string, error) {
	found, peer, err := v.roomAndPeer(c)
	if err != nil {
		return "", err
	}
	share, err := v.Unshare(c.ctx, c.from, found.ID, peer)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Stopped sharing %s with %s. The next sync removes the copy there.", found.Name, share.Peer), nil
}

// copied handles /rooms replica.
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
		fmt.Sprintf("Local events: %d of %d, synced %s.", copied.Room.Latest, copied.Known, when(copied.Synced))}
	if !copied.Room.Live() {
		lines = append(lines, "Disbanded by host "+when(copied.Room.Disbanded)+".")
	}
	waiting, refused := 0, []string{}
	for _, op := range ops {
		if op.Acked {
			refused = append(refused, "• "+changeWords(lang.English(), op.Op)+": "+op.Error)
			continue
		}
		waiting++
	}
	if waiting > 0 {
		lines = append(lines, strs.Count(waiting, "change")+" pending sync to host.")
	}
	if len(refused) > 0 {
		lines = append(lines, "Rejected by host:")
		lines = append(lines, refused...)
	}
	if copied.Work != nil && len(copied.Work.Tasks) > 0 {
		lines = append(lines, fmt.Sprintf("Host last reported %s in progress.", strs.Count(len(copied.Work.Tasks), "reply")))
	}
	return strings.Join(lines, "\n"), nil
}

// promoted handles /rooms promote.
func (v *Verbs) promoted(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Specify the shared room and an optional takeover reason.")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	promoted, err := v.Promote(c.ctx, c.from, found.ID, c.Text(1))
	if err != nil {
		return "", err
	}
	said := fmt.Sprintf("%s is now hosted here at epoch %d. The previous host will step down on its next sync.", promoted.Room.Name, promoted.Room.Epoch)
	if promoted.Applied > 0 {
		said += " " + strs.Count(promoted.Applied, "change") + " queued locally applied."
	}
	if len(promoted.Failed) > 0 {
		said += " Failed: " + strings.Join(promoted.Failed, "; ")
	}
	return said, nil
}

// worked handles /rooms work.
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
		lines = append(lines, "", fmt.Sprintf("**Work by %s at epoch %d**, through event %d at %s", record.Authority, record.Epoch, record.Through,
			when(record.Captured)))
		if record.Partial != "" {
			lines = append(lines, "Work list truncated due to size limits.")
		}
		for _, task := range record.Tasks {
			lines = append(lines, fmt.Sprintf("• %s: %s, try %d", task.Answers, task.Status, task.Generation))
		}
		for _, run := range record.Runs {
			lines = append(lines, fmt.Sprintf("• run %s by %s at %s, try %d", run.Run, run.Profile, run.Installation, run.Generation))
		}
		if record.Stop.Seq > 0 {
			lines = append(lines, fmt.Sprintf("Stopped last at event %d.", record.Stop.Seq))
		}
	}
	return strings.Join(lines, "\n"), nil
}
