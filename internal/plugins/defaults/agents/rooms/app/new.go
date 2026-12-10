package app

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// Matches valid member handles (same syntax as room IDs)
var handleShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// Maximum character length for a member handle
const handleChars = 128

// Choice IDs and prefixes for the member selection step
const (
	createNow   = "create"
	nameMembers = "name"
	seatPrefix  = "seat:"
	peerPrefix  = "peer:"
)

// Multi-step room creation flow over the hub
type founding struct {
	d     *desk
	hub   *cards.Hub
	caps  *roomsv1.CapabilitiesResponse
	peers []*roomsv1.Peer
	flow  *tui.Flow
	// Reused room ID so retries after transient errors are idempotent
	id string
	// Room name entered in the first step
	called string
}

// Selected room member candidate (either a local profile or a peer profile)
type pick struct {
	profile string
	peer    string
	there   string
}

// String formats the candidate member label for display on a single line.
func (p pick) String() string {
	switch {
	case p.peer == "":
		return plain(p.profile)
	case p.there == "":
		return plain(p.peer)
	}
	return plain(p.there) + " on " + plain(p.peer)
}

// Returns the default handle for the candidate member.
func (p pick) handle() string {
	return cmp.Or(p.profile, p.there, p.peer)
}

// Converts the candidate into a protobuf Member specification.
func (p pick) member(handle, name string) *roomsv1.Member {
	if p.peer == "" {
		return &roomsv1.Member{Profile: p.profile, Handle: handle, Name: name}
	}
	return &roomsv1.Member{Peer: p.peer, PeerProfile: p.there, Handle: handle, Name: name}
}

// Joins selected member labels into a readable list.
func picked(chosen []pick) string {
	names := make([]string, len(chosen))
	for i, each := range chosen {
		names[i] = each.String()
	}
	return strs.And(names)
}

// Starts the interactive room creation wizard, loading capabilities and available peers first.
func (d *desk) create(hub *cards.Hub) tea.Cmd {
	hub.Busy("Loading available profiles...")
	type ready struct {
		caps  *roomsv1.CapabilitiesResponse
		peers []*roomsv1.Peer
	}
	return tui.Call(hub, func() (ready, error) {
		caps, err := d.service.Capabilities(d.kit.Env.Ctx, &roomsv1.CapabilitiesRequest{})
		if err != nil {
			return ready{}, err
		}
		known, err := d.service.Peers(d.kit.Env.Ctx, &roomsv1.PeersRequest{})
		if err != nil {
			return ready{}, err
		}
		return ready{caps: caps, peers: known.GetPeers()}, nil
	}, func(got ready) tea.Cmd {
		hub.Quiet()
		d.caps = got.caps
		if least, seatable := int(got.caps.GetLeastMembers()), len(got.caps.GetProfiles()); seatable < least && len(got.peers) == 0 {
			return hub.Fail(seats(least, seatable))
		}
		n := &founding{d: d, hub: hub, caps: got.caps, peers: got.peers, flow: d.kit.Flow(hub, "New room"), id: "room-" + strs.Random(8)}
		return n.name()
	})
}

// Prompts for the room name.
func (n *founding) name() tea.Cmd {
	field := cards.Field{ID: "name", Label: "Name", Required: true, Check: n.d.named}
	return n.flow.Ask("Room name", []cards.Field{field}, "", func(values map[string]string) tea.Cmd {
		n.called = strings.TrimSpace(values["name"])
		return n.seat(nil)
	})
}

// Prompts to add local or peer members until at least least members are selected, then offers creation or custom naming.
func (n *founding) seat(chosen []pick) tea.Cmd {
	least, most := int(n.caps.GetLeastMembers()), int(n.caps.GetMostMembers())
	name := plain(n.called)
	var choices []tui.Choice
	if len(chosen) >= least {
		choices = append(choices,
			tui.Choice{ID: createNow, Title: "Create " + name, Group: "Done", Verb: "Create",
				Detail: "Adds " + picked(chosen) + ", each addressed by profile name"},
			tui.Choice{ID: nameMembers, Title: "Name members", Group: "Done", Verb: "Next",
				Detail: "Customize each member's handle and display name"})
	}
	if len(chosen) < most {
		for _, profile := range n.caps.GetProfiles() {
			if !slices.ContainsFunc(chosen, func(p pick) bool { return p.peer == "" && p.profile == profile }) {
				choices = append(choices, tui.Choice{ID: seatPrefix + profile, Title: plain(profile), Detail: "Add profile to the room",
					Group: "Profiles", Verb: "Add"})
			}
		}
		for _, peer := range n.peers {
			detail := "Add a profile from " + plain(peer.GetUrl())
			if !peer.GetKeyed() {
				detail = "Missing peer key. Add a key with /peers set " + plain(peer.GetName()) + " --key."
			}
			choices = append(choices, tui.Choice{ID: peerPrefix + peer.GetName(), Title: plain(peer.GetName()), Detail: detail,
				Group: "Peers", Verb: "Add"})
		}
	}
	intro := "Add the first member to " + name + ". A room supports " + strconv.Itoa(least) + " to " + strconv.Itoa(most) + " members."
	switch {
	case len(chosen) >= most:
		intro = "Added " + picked(chosen) + " (room member limit reached)."
	case len(chosen) >= least:
		intro = "Added " + picked(chosen) + ". Add another member or create the room."
	case len(chosen) > 0:
		intro = "Added " + picked(chosen) + ". Add at least " + strs.Count(least-len(chosen), "more member") + "."
	}
	return n.flow.PickVerb(intro, choices, "", "", func(choice tui.Choice) tea.Cmd {
		switch choice.ID {
		case createNow:
			members := make([]*roomsv1.Member, len(chosen))
			for i, each := range chosen {
				members[i] = each.member("", "")
			}
			return n.found(members)
		case nameMembers:
			return n.handles(chosen)
		}
		if peer, ok := strings.CutPrefix(choice.ID, peerPrefix); ok {
			return n.there(chosen, peer)
		}
		profile, _ := strings.CutPrefix(choice.ID, seatPrefix)
		return n.seat(append(slices.Clone(chosen), pick{profile: profile}))
	})
}

// Prompts for which profile on peer to add, defaulting to the peer's own profile when left blank.
func (n *founding) there(chosen []pick, peer string) tea.Cmd {
	at := slices.IndexFunc(n.peers, func(p *roomsv1.Peer) bool { return p.GetName() == peer })
	shown := plain(peer)
	if at >= 0 && !n.peers[at].GetKeyed() {
		return n.hub.Fail("Peer " + shown + " has no key configured. Add a key with /peers set " + shown + " --key.")
	}
	own := ""
	if at >= 0 {
		own = plain(n.peers[at].GetProfile())
	}
	field := cards.Field{ID: "profile", Label: "Remote profile", Value: own,
		Help: "Profile on " + shown + " to add to the room. Leave blank for the peer's default profile."}
	return n.flow.Ask("Profile on "+shown+" to add", []cards.Field{field}, "Add", func(values map[string]string) tea.Cmd {
		chose := pick{peer: peer, there: strings.TrimSpace(values["profile"])}
		if slices.Contains(chosen, chose) {
			return n.hub.Fail(chose.String() + " is already added.")
		}
		return n.seat(append(slices.Clone(chosen), chose))
	})
}

// Prompts for custom handles and display names for each selected member before creating the room.
func (n *founding) handles(chosen []pick) tea.Cmd {
	var fields []cards.Field
	for i, each := range chosen {
		at := strconv.Itoa(i)
		fields = append(fields,
			cards.Field{ID: "handle" + at, Label: each.String() + " handle", Value: plain(each.handle()), Required: true, Check: handled,
				Help: "Name used after @ (letters, digits, and . _ : - after the first character)"},
			cards.Field{ID: "name" + at, Label: "Display name for " + each.String(), Value: plain(each.handle()), Help: "Display name"})
	}
	return n.flow.Ask("Member handles and display names", fields, "Create", func(values map[string]string) tea.Cmd {
		members := make([]*roomsv1.Member, len(chosen))
		taken := map[string]string{}
		for i, each := range chosen {
			at := strconv.Itoa(i)
			handle := strings.TrimSpace(values["handle"+at])
			if other, twice := taken[strings.ToLower(handle)]; twice {
				return n.hub.Fail(other + " and " + each.String() + " both use handle @" + handle + ". Give each member a unique handle.")
			}
			taken[strings.ToLower(handle)] = each.String()
			members[i] = each.member(handle, strings.TrimSpace(values["name"+at]))
		}
		return n.found(members)
	})
}

// Validates a member handle, returning an error message or empty string if valid or blank.
func handled(value string) string {
	handle := strings.TrimSpace(value)
	switch {
	case handle == "":
		return ""
	case strings.EqualFold(handle, "all") || strings.EqualFold(handle, "everyone"):
		return "@all and @everyone address all members and cannot be used as a handle."
	case len(handle) > handleChars || !handleShape.MatchString(handle):
		return "Handles must start with a letter or digit, contain only letters, digits, or . _ : -, and be at most " +
			strconv.Itoa(handleChars) + " characters."
	}
	return ""
}

// Creates the room with the chosen members, opens its window, and closes the creation wizard.
func (n *founding) found(members []*roomsv1.Member) tea.Cmd {
	request := &roomsv1.CreateRequest{Id: n.id, Name: n.called, Members: members}
	busy := "Creating room..."
	if slices.ContainsFunc(members, func(m *roomsv1.Member) bool { return m.GetPeer() != "" }) {
		busy = "Inviting peer members and creating room..."
	}
	n.hub.Busy(busy)
	return tui.Call(n.hub, func() (*roomsv1.CreateResponse, error) {
		return n.d.service.Create(n.d.kit.Env.Ctx, request)
	}, func(made *roomsv1.CreateResponse) tea.Cmd {
		kept := made.GetRoom()
		name := cmp.Or(kept.GetName(), n.called)
		// Display confirmation in the hub footer and as a toast after closing
		done := n.hub.Done("Created " + name + ".")
		return tea.Batch(done, n.hub.Leave(), n.d.openRoom(cmp.Or(kept.GetId(), n.id), name))
	})
}
