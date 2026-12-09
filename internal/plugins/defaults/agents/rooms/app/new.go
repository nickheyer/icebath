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

// handleShape matches a member handle. Handles follow the same shape as room ids.
var handleShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// handleChars caps the length of a member handle in characters, the same cap that room ids have
const handleChars = 128

// The seating step uses these choice IDs. createNow and nameMembers end the step instead of seating another member, and seatPrefix and
// peerPrefix start the ID for a choice that seats one member.
const (
	createNow   = "create"
	nameMembers = "name"
	seatPrefix  = "seat:"
	peerPrefix  = "peer:"
)

// founding builds a room in steps over the hub. It asks for the room name, then for one member at a time from the seatable profiles and
// the peers set up in the current profile, then, when the user picks Name members, for the handle and name for each member.
type founding struct {
	d     *desk
	hub   *cards.Hub
	caps  *roomsv1.CapabilitiesResponse
	peers []*roomsv1.Peer
	flow  *tui.Flow
	// Room ID that every try in this job sends, so a retry after a lost answer returns the room that the first try created
	id string
	// Name given at the first step
	called string
}

// pick is a member chosen for a new room: a local profile, or a profile on a peer. For a peer member, the there field is the profile on
// that peer, and an empty there field seats the peer server's own profile.
type pick struct {
	profile string
	peer    string
	there   string
}

// String returns the label a user reads for the member, made safe to draw on one line. It is the profile for a local member, the peer for
// the peer server's own profile, and "profile of peer" otherwise.
func (p pick) String() string {
	switch {
	case p.peer == "":
		return plain(p.profile)
	case p.there == "":
		return plain(p.peer)
	}
	return plain(p.there) + " of " + plain(p.peer)
}

// handle returns the member's default handle: the local profile, otherwise the profile on the peer, otherwise the peer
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

// picked joins the labels for the chosen members into a list such as "a, b and c"
func picked(chosen []pick) string {
	names := make([]string, len(chosen))
	for i, each := range chosen {
		names[i] = each.String()
	}
	return strs.And(names)
}

// create makes a room in steps over the hub. It first reads the profiles a room may seat, the member limits and the peers, since a room
// may also seat profiles on peers. The new room opens in its own window and the dialog closes.
func (d *desk) create(hub *cards.Hub) tea.Cmd {
	hub.Busy("Reading the profiles a room may seat...")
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
	field := cards.Field{ID: "name", Label: "Name", Required: true, Check: n.d.named}
	return n.flow.Ask("Room name", []cards.Field{field}, "", func(values map[string]string) tea.Cmd {
		n.called = strings.TrimSpace(values["name"])
		return n.seat(nil)
	})
}

// seat asks for one more member from the unseated profiles and the peers until the room reaches its member limit. Once the room has the
// minimum number of members, the user can create it from this step or choose member handles and names first.
func (n *founding) seat(chosen []pick) tea.Cmd {
	least, most := int(n.caps.GetLeastMembers()), int(n.caps.GetMostMembers())
	name := plain(n.called)
	var choices []tui.Choice
	if len(chosen) >= least {
		choices = append(choices,
			tui.Choice{ID: createNow, Title: "Create " + name, Group: "Done", Verb: "Create",
				Detail: "Seats " + picked(chosen) + ", each addressed by the name of its profile"},
			tui.Choice{ID: nameMembers, Title: "Name members", Group: "Done", Verb: "Next",
				Detail: "Choose each member's handle and display name"})
	}
	if len(chosen) < most {
		for _, profile := range n.caps.GetProfiles() {
			if !slices.ContainsFunc(chosen, func(p pick) bool { return p.peer == "" && p.profile == profile }) {
				choices = append(choices, tui.Choice{ID: seatPrefix + profile, Title: plain(profile), Detail: "Seat the profile in the room",
					Group: "Profiles", Verb: "Seat"})
			}
		}
		for _, peer := range n.peers {
			detail := "Seat a profile from the icebath at " + plain(peer.GetUrl())
			if !peer.GetKeyed() {
				detail = "Has no key, so it can't seat a profile. Add a key with /peers set " + plain(peer.GetName()) + " --key."
			}
			choices = append(choices, tui.Choice{ID: peerPrefix + peer.GetName(), Title: plain(peer.GetName()), Detail: detail,
				Group: "Peers", Verb: "Seat"})
		}
	}
	intro := "Seat the first member of " + name + ". A room seats " + strconv.Itoa(least) + " to " + strconv.Itoa(most) + " members."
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

// there asks which peer profile the room seats. An empty answer seats the peer server's own profile
func (n *founding) there(chosen []pick, peer string) tea.Cmd {
	at := slices.IndexFunc(n.peers, func(p *roomsv1.Peer) bool { return p.GetName() == peer })
	shown := plain(peer)
	if at >= 0 && !n.peers[at].GetKeyed() {
		return n.hub.Fail("The peer " + shown + " has no key, so it can't seat a profile. Add a key with /peers set " + shown + " --key.")
	}
	own := ""
	if at >= 0 {
		own = plain(n.peers[at].GetProfile())
	}
	field := cards.Field{ID: "profile", Label: "Profile there", Value: own,
		Help: "Profile on " + shown + " that answers in the room. Leave empty for the peer server's own profile."}
	return n.flow.Ask("Profile on "+shown+" to seat", []cards.Field{field}, "Seat", func(values map[string]string) tea.Cmd {
		chose := pick{peer: peer, there: strings.TrimSpace(values["profile"])}
		if slices.Contains(chosen, chose) {
			return n.hub.Fail(chose.String() + " is seated already.")
		}
		return n.seat(append(slices.Clone(chosen), chose))
	})
}

// handles asks for the handle and display name of each member, then makes the room. Both fields start with the member's default handle.
func (n *founding) handles(chosen []pick) tea.Cmd {
	var fields []cards.Field
	for i, each := range chosen {
		at := strconv.Itoa(i)
		fields = append(fields,
			cards.Field{ID: "handle" + at, Label: each.String() + " handle", Value: plain(each.handle()), Required: true, Check: handled,
				Help: "Name used after @. Letters and digits, plus . _ : - after the first character"},
			cards.Field{ID: "name" + at, Label: "Name of " + each.String(), Value: plain(each.handle()), Help: "Sources"})
	}
	return n.flow.Ask("How each member is addressed and what you read for it", fields, "Create", func(values map[string]string) tea.Cmd {
		members := make([]*roomsv1.Member, len(chosen))
		taken := map[string]string{}
		for i, each := range chosen {
			at := strconv.Itoa(i)
			handle := strings.TrimSpace(values["handle"+at])
			if other, twice := taken[strings.ToLower(handle)]; twice {
				return n.hub.Fail(other + " and " + each.String() + " both have the handle @" + handle + ". Give each a unique handle.")
			}
			taken[strings.ToLower(handle)] = each.String()
			members[i] = each.member(handle, strings.TrimSpace(values["name"+at]))
		}
		return n.found(members)
	})
}

// handled checks a typed handle and returns what is wrong with it. It returns an empty string for a valid handle and for a blank field,
// which the required check reports.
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

// found makes the room with the members and seats peer members on their own icebaths first. It then opens the room in its own window,
// closes the dialog and reports that the room was made.
func (n *founding) found(members []*roomsv1.Member) tea.Cmd {
	request := &roomsv1.CreateRequest{Id: n.id, Name: n.called, Members: members}
	busy := "Making the room..."
	if slices.ContainsFunc(members, func(m *roomsv1.Member) bool { return m.GetPeer() != "" }) {
		busy = "Seating the members of peers and making the room..."
	}
	n.hub.Busy(busy)
	return tui.Call(n.hub, func() (*roomsv1.CreateResponse, error) {
		return n.d.service.Create(n.d.kit.Env.Ctx, request)
	}, func(made *roomsv1.CreateResponse) tea.Cmd {
		kept := made.GetRoom()
		name := cmp.Or(kept.GetName(), n.called)
		// The hub shows the message along the bottom first, and the dialog repeats it in a toast when it closes
		done := n.hub.Done("Created " + name + ".")
		return tea.Batch(done, n.hub.Leave(), n.d.openRoom(cmp.Or(kept.GetId(), n.id), name))
	})
}
