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

// Shape of a handle a member is addressed by, as the ids of the rooms are shaped, and the most characters it takes
var handleShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

const handleChars = 128

// Choices of the step that seats the members which end it rather than seat one more, and the starts of those that seat one
const (
	createNow   = "create"
	nameMembers = "name"
	seatPrefix  = "seat:"
	peerPrefix  = "peer:"
)

// A room being made in steps over the hub: its name, then its members one at a time from the profiles it may seat and the peers of the
// profile in front, then, when asked for, the handle and name of each
type founding struct {
	d     *desk
	hub   *cards.Hub
	caps  *roomsv1.CapabilitiesResponse
	peers []*roomsv1.Peer
	flow  *tui.Flow
	// Id the room is made under, the same for every try of this job, so a try after one whose answer was lost gives the room it made
	id string
	// Name given at the first step
	called string
}

// A member chosen for a room being made: a profile of this computer, or a profile of a peer, the peer's own for none
type pick struct {
	profile string
	peer    string
	there   string
}

// What a person reads for a member chosen: the profile, or the profile there of the peer
func (p pick) String() string {
	switch {
	case p.peer == "":
		return p.profile
	case p.there == "":
		return p.peer
	}
	return p.there + " of " + p.peer
}

// Handle a member chosen is addressed by until changed: the profile of this computer, else the profile there, else the peer
func (p pick) handle() string {
	return cmp.Or(p.profile, p.there, p.peer)
}

// The member a room being made seats for the one chosen
func (p pick) member(handle, name string) *roomsv1.Member {
	if p.peer == "" {
		return &roomsv1.Member{Profile: p.profile, Handle: handle, Name: name}
	}
	return &roomsv1.Member{Peer: p.peer, PeerProfile: p.there, Handle: handle, Name: name}
}

// What the members chosen read as, joined
func picked(chosen []pick) string {
	names := make([]string, len(chosen))
	for i, each := range chosen {
		names[i] = each.String()
	}
	return strs.And(names)
}

// Makes a room in steps over the hub, reading first the profiles a room may seat, how many it seats and the peers whose profiles it may
// seat too; the room opens in a window of its own once made, the dialog closing
func (d *desk) create(hub *cards.Hub) tea.Cmd {
	hub.Busy("Reading the profiles a room may seat…")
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

// Asks the name of the room
func (n *founding) name() tea.Cmd {
	field := cards.Field{ID: "name", Label: "Name", Required: true, Help: "What the room is called, such as Release planning",
		Check: n.d.named}
	return n.flow.Ask("Name the room", []cards.Field{field}, "", func(values map[string]string) tea.Cmd {
		n.called = strings.TrimSpace(values["name"])
		return n.seat(nil)
	})
}

// Asks for one more member among the profiles not seated yet and the profiles of the peers, until the room seats as many as it may; once it
// seats as few as it may, the room can be made from here, or the members named first
func (n *founding) seat(chosen []pick) tea.Cmd {
	least, most := int(n.caps.GetLeastMembers()), int(n.caps.GetMostMembers())
	var choices []tui.Choice
	if len(chosen) >= least {
		choices = append(choices,
			tui.Choice{ID: createNow, Title: "Create " + n.called, Group: "Done", Verb: "Create",
				Detail: "Seats " + picked(chosen) + ", each addressed by the name of its profile"},
			tui.Choice{ID: nameMembers, Title: "Name the members first", Group: "Done", Verb: "Next",
				Detail: "Choose the handle each is addressed by and the name you read for it"})
	}
	if len(chosen) < most {
		for _, profile := range n.caps.GetProfiles() {
			if !slices.ContainsFunc(chosen, func(p pick) bool { return p.peer == "" && p.profile == profile }) {
				choices = append(choices, tui.Choice{ID: seatPrefix + profile, Title: profile, Detail: "Seat the profile in the room",
					Group: "Profiles", Verb: "Seat"})
			}
		}
		for _, peer := range n.peers {
			detail := "Seat a profile of the icebath at " + peer.GetUrl()
			if !peer.GetKeyed() {
				detail = "Keeps no key, so it can't seat a profile. Give it one in /peers set " + peer.GetName() + " --key."
			}
			choices = append(choices, tui.Choice{ID: peerPrefix + peer.GetName(), Title: peer.GetName(), Detail: detail, Group: "Peers",
				Verb: "Seat"})
		}
	}
	intro := "Seat the first member of " + n.called + ". A room seats " + strconv.Itoa(least) + " to " + strconv.Itoa(most) + " members."
	switch {
	case len(chosen) >= most:
		intro = "Seated " + picked(chosen) + ", as many as a room seats."
	case len(chosen) >= least:
		intro = "Seated " + picked(chosen) + ". Seat another, or create the room."
	case len(chosen) > 0:
		intro = "Seated " + picked(chosen) + ". Seat " + strs.Count(least-len(chosen), "more member") + " at least."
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

// Asks which profile of the peer the room seats, the one its server runs on for none
func (n *founding) there(chosen []pick, peer string) tea.Cmd {
	at := slices.IndexFunc(n.peers, func(p *roomsv1.Peer) bool { return p.GetName() == peer })
	if at >= 0 && !n.peers[at].GetKeyed() {
		return n.hub.Fail("The peer " + peer + " keeps no key, so it can't seat a profile. Give it one in /peers set " + peer + " --key.")
	}
	own := ""
	if at >= 0 {
		own = n.peers[at].GetProfile()
	}
	field := cards.Field{ID: "profile", Label: "Profile there", Value: own, Placeholder: "The server's own",
		Help: "The profile of " + peer + " that answers in the room, the one its server runs on when empty"}
	return n.flow.Ask("Which profile of "+peer+" the room seats", []cards.Field{field}, "Seat", func(values map[string]string) tea.Cmd {
		chose := pick{peer: peer, there: strings.TrimSpace(values["profile"])}
		if slices.Contains(chosen, chose) {
			return n.hub.Fail(chose.String() + " is seated already.")
		}
		return n.seat(append(slices.Clone(chosen), chose))
	})
}

// Asks the handle each member is addressed by, its profile's name until changed, and the name a person reads for it, then makes the room
func (n *founding) handles(chosen []pick) tea.Cmd {
	var fields []cards.Field
	for i, each := range chosen {
		at := strconv.Itoa(i)
		fields = append(fields,
			cards.Field{ID: "handle" + at, Label: "Handle of " + each.String(), Value: each.handle(), Required: true, Check: handled,
				Help: "What it is addressed by after an @: letters and digits, and . _ : - after the first"},
			cards.Field{ID: "name" + at, Label: "Name of " + each.String(), Placeholder: each.handle(),
				Help: "What you read for it, its handle when empty"})
	}
	return n.flow.Ask("How each member is addressed and what you read for it", fields, "Create", func(values map[string]string) tea.Cmd {
		members := make([]*roomsv1.Member, len(chosen))
		taken := map[string]string{}
		for i, each := range chosen {
			at := strconv.Itoa(i)
			handle := strings.TrimSpace(values["handle"+at])
			if other, twice := taken[strings.ToLower(handle)]; twice {
				return n.hub.Fail(other + " and " + each.String() + " are both addressed as @" + handle + ". Give each a handle of its own.")
			}
			taken[strings.ToLower(handle)] = each.String()
			members[i] = each.member(handle, strings.TrimSpace(values["name"+at]))
		}
		return n.found(members)
	})
}

// What a check of a handle as typed says of it: nothing for one a member may be addressed by
func handled(value string) string {
	handle := strings.TrimSpace(value)
	switch {
	case handle == "":
		return ""
	case strings.EqualFold(handle, "all") || strings.EqualFold(handle, "everyone"):
		return "@all and @everyone address every member, so no member is called that."
	case len(handle) > handleChars || !handleShape.MatchString(handle):
		return "A handle is letters and digits, and . _ : - after the first, " + strconv.Itoa(handleChars) + " characters at most."
	}
	return ""
}

// Makes the room seating the members, those of peers at their icebaths first, then opens it in a window of its own and closes the dialog,
// saying it was made
func (n *founding) found(members []*roomsv1.Member) tea.Cmd {
	request := &roomsv1.CreateRequest{Id: n.id, Name: n.called, Members: members}
	busy := "Making the room…"
	if slices.ContainsFunc(members, func(m *roomsv1.Member) bool { return m.GetPeer() != "" }) {
		busy = "Seating the members of peers and making the room…"
	}
	n.hub.Busy(busy)
	return tui.Call(n.hub, func() (*roomsv1.CreateResponse, error) {
		return n.d.service.Create(n.d.kit.Env.Ctx, request)
	}, func(made *roomsv1.CreateResponse) tea.Cmd {
		kept := made.GetRoom()
		name := cmp.Or(kept.GetName(), n.called)
		// Said along the bottom first, so the dialog says it again as a toast as it closes
		done := n.hub.Done("Created " + name + ".")
		return tea.Batch(done, n.hub.Leave(), n.d.openRoom(cmp.Or(kept.GetId(), n.id), name))
	})
}
