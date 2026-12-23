package server

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// setup handles /rooms settings <room> [purpose|notes|routing|lead] [value]: it shows the room settings, or changes one of them and
// keeps the others.
func (v *Verbs) setup(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Specify a room ID or name.")
	}
	found, err := v.pick(c.ctx, c.Words[0], true)
	if err != nil {
		return "", err
	}
	current, err := v.Settings(c.ctx, c.from, found.ID)
	if err != nil {
		return "", err
	}
	if len(c.Words) == 1 {
		return found.Name + ": " + strings.TrimPrefix(configured(cast{roster: found.Members}, current), "Updated room settings: "), nil
	}
	value := strings.TrimSpace(c.Text(2))
	purpose, notes := current.Purpose, current.Notes
	var routing, lead *string
	switch strings.ToLower(c.Words[1]) {
	case "purpose":
		purpose = value
	case "notes":
		notes = value
	case "routing":
		mode, leader, _ := strings.Cut(value, " ")
		mode = strings.ToLower(strings.TrimSpace(mode))
		routing = &mode
		if leader = strings.TrimSpace(leader); leader != "" {
			id, err := seatNamed(found, leader)
			if err != nil {
				return "", err
			}
			lead = &id
		}
	case "lead":
		id, err := seatNamed(found, value)
		if err != nil {
			return "", err
		}
		mode := room.RoutingLead
		routing, lead = &mode, &id
	default:
		return "", c.Wrong(fmt.Sprintf("Unknown setting %s. Change purpose, notes, routing, or lead.", strs.Typed(c.Words[1])))
	}
	saved, _, _, err := v.Configure(c.ctx, c.from, found.ID, "", purpose, notes, routing, lead)
	if err != nil {
		return "", err
	}
	if _, ok, err := v.copyOf(c.ctx, found.ID, false); err == nil && ok {
		return "Queued the settings change for the icebath hosting " + found.Name + ".", nil
	}
	return found.Name + ": " + strings.TrimPrefix(configured(cast{roster: found.Members}, saved), "Updated room settings: "), nil
}

// seatNamed resolves a member of found by handle (with or without @), member ID, or display name.
func seatNamed(found room.Room, word string) (string, error) {
	word = strings.TrimPrefix(strings.TrimSpace(word), "@")
	for _, member := range found.Members {
		if strings.EqualFold(member.Handle, word) || strings.EqualFold(member.ID, word) || strings.EqualFold(member.Name, word) {
			return member.ID, nil
		}
	}
	return "", refuse(room.ErrInvalid, "%s is not a member of %s. Run /rooms show %s to list its members.", word, found.Name, found.ID)
}

// staffed handles /rooms members <room> add|remove <profile or member>...: it changes the roster of an idle room while keeping the
// other members as they are.
func (v *Verbs) staffed(c *call) (string, error) {
	if len(c.Words) < 3 {
		return "", c.Wrong("Specify the room, add or remove, and at least one profile or member.")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	members := slices.Clone(found.Members)
	switch strings.ToLower(c.Words[1]) {
	case "add":
		for _, name := range c.Words[2:] {
			name = strings.TrimSpace(name)
			if peer, there, remote := strings.Cut(name, "/"); remote {
				members = append(members, room.Member{Peer: &room.Peer{Name: peer, Profile: there}})
				continue
			}
			members = append(members, room.Member{Profile: name})
		}
	case "remove":
		for _, name := range c.Words[2:] {
			id, err := seatNamed(found, name)
			if err != nil {
				return "", err
			}
			members = slices.DeleteFunc(members, func(member room.Member) bool { return member.ID == id })
		}
	default:
		return "", c.Wrong(fmt.Sprintf("Unknown change %s. Use add or remove.", strs.Typed(c.Words[1])))
	}
	edited, existed, err := v.EditMembers(c.ctx, c.from, found.ID, "", found.Revision, members)
	if err != nil {
		return "", err
	}
	if _, ok, err := v.copyOf(c.ctx, found.ID, false); err == nil && ok {
		return "Queued the member change for the icebath hosting " + found.Name + ".", nil
	}
	names := make([]string, len(edited.Members))
	for i, member := range edited.Members {
		names[i] = named(member)
	}
	if existed {
		return found.Name + " already has these members: " + strs.And(names) + ".", nil
	}
	return found.Name + " members: " + strs.And(names) + ".", nil
}
