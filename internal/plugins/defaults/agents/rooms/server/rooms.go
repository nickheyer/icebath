package server

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	roomsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Rooms the caller sees, each with how its work stands at a glance, the disbanded ones whose logs are kept too when asked: first the rooms
// of this computer the caller owns, the one that changed last first, then the copies kept here of rooms other icebaths share with this
// one. A room of another owner, or of none, is left out. At most limit rooms after the first offset rooms the caller sees, as many as one
// list gives for 0, and whether more come after them, so a page stays full and the next page starts at the room after it
func (v *Verbs) List(ctx context.Context, from From, disbanded bool, limit, offset int) ([]State, bool, error) {
	if limit == 0 {
		limit = room.PageLimit
	}
	if limit < 1 || limit > room.PageLimit {
		return nil, false, refuse(room.ErrInvalid, "A list of rooms gives between 1 and %d rooms at once.", room.PageLimit)
	}
	if offset < 0 {
		return nil, false, refuse(room.ErrInvalid, "A list of rooms starts at the first room or after it.")
	}
	authority, err := v.store.Authority(ctx)
	if err != nil {
		return nil, false, err
	}
	// Counts each room the caller sees as the walk meets it: one before the page is passed over, one on it is added, and the one after
	// it says more come and ends the walk
	at, more := 0, false
	paged := func(add func()) bool {
		switch {
		case at >= offset+limit:
			more = true
			return false
		case at >= offset:
			add()
		}
		at++
		return true
	}
	var listed []room.Room
	if err := v.owned(ctx, disbanded, func(found room.Room) bool {
		return paged(func() { listed = append(listed, found) })
	}); err != nil {
		return nil, false, err
	}
	var copies []room.Replica
	if !more {
		replicas, err := v.store.Replicas(ctx, disbanded)
		if err != nil {
			return nil, false, err
		}
		for _, copied := range replicas {
			if !paged(func() { copies = append(copies, copied) }) {
				break
			}
		}
	}
	out := make([]State, 0, len(listed)+len(copies))
	if len(listed) > 0 {
		standings, err := v.store.Standings(ctx)
		if err != nil {
			return nil, false, err
		}
		shares, err := v.store.Shares(ctx, "")
		if err != nil {
			return nil, false, err
		}
		for _, found := range listed {
			standing := standings[found.ID]
			state := State{Room: found, Here: found.Authority == authority, Standing: standing}
			for _, share := range shares {
				if share.Room == found.ID {
					state.Shares = append(state.Shares, share)
				}
			}
			// Why the preparation of a stalled room failed is read of the rooms that stalled alone
			if standing.Stalled {
				if state.Stall, err = v.store.Stalled(ctx, found.ID); err != nil {
					return nil, false, err
				}
			}
			out = append(out, state)
		}
	}
	for _, copied := range copies {
		state, err := v.replicaState(ctx, copied, false)
		if err != nil {
			return nil, false, err
		}
		out = append(out, state)
	}
	return out, more, nil
}

// The room of the id with how its work stands, a disbanded one whose log is kept too when asked: every reply by standing, the replies
// not over, the approvals they wait on, the stall of its preparation, whether some icebath runs it, how its last discussion stands for
// letting it go on, how it reaches its members of other icebaths and the peers it is shared with. Of a copy of a room another icebath
// hosts, how its home last told it. room.ErrOwner refuses a room of this computer the caller does not own
func (v *Verbs) State(ctx context.Context, from From, id string, disbanded bool) (State, error) {
	if copied, ok, err := v.copyOf(ctx, id, disbanded); err != nil {
		return State{}, err
	} else if ok {
		return v.replicaState(ctx, copied, true)
	}
	found, err := v.store.Room(ctx, id, disbanded)
	if err != nil {
		return State{}, err
	}
	if err := v.admits(ctx, found); err != nil {
		return State{}, err
	}
	authority, err := v.store.Authority(ctx)
	if err != nil {
		return State{}, err
	}
	counts, err := v.store.Counts(ctx, found.ID)
	if err != nil {
		return State{}, err
	}
	tasks, err := v.store.Tasks(ctx, found.ID, room.Queued, room.Running, room.Stopping, room.Indeterminate, room.Deferred)
	if err != nil {
		return State{}, err
	}
	asks, err := v.store.Waiting(ctx, found.ID)
	if err != nil {
		return State{}, err
	}
	stall, err := v.store.Stalled(ctx, found.ID)
	if err != nil {
		return State{}, err
	}
	_, held, err := v.store.Lease(ctx, found.ID)
	if err != nil {
		return State{}, err
	}
	// A disbanded room has no discussion to let go on
	var pause room.Pause
	if found.Live() {
		if pause, err = v.store.Pause(ctx, found.ID, ""); err != nil {
			return State{}, err
		}
	}
	unanswered := 0
	for _, ask := range asks {
		if ask.Choice == "" {
			unanswered++
		}
	}
	links, err := v.store.Links(ctx, found.ID)
	if err != nil {
		return State{}, err
	}
	shares, err := v.store.Shares(ctx, found.ID)
	if err != nil {
		return State{}, err
	}
	state := State{Room: found, Here: found.Authority == authority, Standing: room.Standing{Counts: counts, Asks: unanswered,
		Stalled: stall.Stalled, Held: held}, Tasks: tasks, Asks: asks, Stall: stall, Pause: pause, Links: map[string]room.Link{},
		Shares: shares}
	for _, kept := range links {
		state.Links[kept.Member] = kept
	}
	return state, nil
}

// Events of the log of the room after the seq given, oldest first, or its newest ones when asked: at most limit of them, as many as one
// read gives for 0, of a disbanded room whose log is kept too when asked. Of a copy, as far as it is kept here. room.ErrOwner refuses a
// room of this computer the caller does not own
func (v *Verbs) Log(ctx context.Context, from From, id string, after int64, limit int, newest, disbanded bool) (room.Page, error) {
	if limit == 0 {
		limit = room.PageLimit
	}
	if copied, ok, err := v.copyOf(ctx, id, disbanded); err != nil {
		return room.Page{}, err
	} else if ok {
		if newest {
			after = max(0, copied.Room.Latest-int64(limit))
		}
		return v.store.ReplicaEvents(ctx, copied.Room.ID, after, limit)
	}
	found, err := v.store.Room(ctx, id, disbanded)
	if err != nil {
		return room.Page{}, err
	}
	if err := v.admits(ctx, found); err != nil {
		return room.Page{}, err
	}
	if newest {
		after = max(0, found.Latest-int64(limit))
	}
	return v.store.Events(ctx, found.ID, after, limit, disbanded)
}

// Makes a room hosted here that seats profiles of this computer, each one Allowed profiles lets sit when it names any, and profiles of
// other icebaths, each seated at its peer first. The caller owns the room it makes, claimed in the write that makes it. The room that is
// there already and false when it is the same one and the caller owns it, at whatever epoch it is hosted by now. A member of another
// icebath that can't be seated, or reached at the address its icebath gives, refuses the room, and so does an id the caller does not
// own, the seats given for it handed back
func (v *Verbs) Create(ctx context.Context, from From, spec room.Spec) (room.Room, bool, error) {
	eligible, err := v.eligible()
	if err != nil {
		return room.Room{}, false, err
	}
	if strings.TrimSpace(spec.ID) == "" {
		spec.ID = room.NewID()
	}
	subject, rule, err := v.actor()
	if err != nil {
		return room.Room{}, false, err
	}
	// A room made under the id of a copy kept here would hide the copy from every verb, and its home could sync it no more
	if copied, ok, err := v.copyOf(ctx, spec.ID, true); err != nil {
		return room.Room{}, false, err
	} else if ok {
		return room.Room{}, false, refuse(room.ErrRoomTaken, "The id %s belongs to %s, a room %s shares with this icebath. Give the new "+
			"room another id.", strings.TrimSpace(spec.ID), copied.Room.Name, copied.Label)
	}
	// The claim is fenced on the epoch the room is hosted at: the first one for an id the store keeps no row for, and the row's own for an
	// id it keeps, so the same room made again answers as it did before
	epoch := int64(1)
	if existing, err := v.store.Room(ctx, spec.ID, true); err == nil {
		epoch = existing.Epoch
	} else if !errors.Is(err, room.ErrNoRoom) && !errors.Is(err, room.ErrInvalid) {
		return room.Room{}, false, err
	}
	invited, err := v.invite(ctx, from, spec)
	if err != nil {
		return room.Room{}, false, err
	}
	members, err := policy.Seat(invited.members, eligible)
	if err != nil {
		return room.Room{}, false, besides(ruled(err), invited.handBack(ctx, v.runtime, spec.ID))
	}
	made, fresh, err := v.store.Create(ctx, room.Spec{ID: spec.ID, Name: spec.Name, Members: members, Owner: &room.OwnerClaim{Epoch: epoch,
		Actor: subject, Rule: rule}})
	if err != nil {
		if errors.Is(err, room.ErrOwner) {
			err = refuse(room.ErrOwner, "The id %s belongs to a room that is not yours, so it can't be made again. Give the new room another "+
				"id.", strings.TrimSpace(spec.ID))
		}
		return room.Room{}, false, besides(err, invited.handBack(ctx, v.runtime, spec.ID))
	}
	if err := invited.keep(ctx, v.runtime, v.store, made); err != nil {
		return room.Room{}, false, err
	}
	return made, fresh, nil
}

// Gives the room that lives another name under the id of the renaming, one made for it when empty. The room and the event as they are
// when that id renamed it so before, and true. Of a copy, queued for its home, which names the room so once it takes it
func (v *Verbs) Rename(ctx context.Context, from From, id, name, event string) (room.Room, room.Event, bool, error) {
	if event = strings.TrimSpace(event); event == "" {
		event = "rename:" + strs.Random(16)
	}
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Room{}, room.Event{}, false, err
	} else if ok {
		if strings.TrimSpace(name) == "" {
			return room.Room{}, room.Event{}, false, refuse(room.ErrInvalid, "A room has a name of up to %d characters.", room.MaxName)
		}
		if _, err := v.queue(ctx, copied, room.OpRename, queuedChange{Name: strings.TrimSpace(name), Event: event}); err != nil {
			return room.Room{}, room.Event{}, false, err
		}
		return copied.Room, room.Event{Room: copied.Room.ID, ID: event, Payload: room.Renaming{Name: strings.TrimSpace(name)}}, false, nil
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Room{}, room.Event{}, false, err
	}
	return v.store.Rename(ctx, found.Binding(), event, name)
}

// Times Disband tries the room again when a grant was held for it while its grants were made owed
const disbandTries = 3

// Disbands the room for good: its work stopped, the grants of its members of other icebaths owed to be revoked at their icebaths, the
// room disbanded, and every session its members answered in ended in the store of the sessions of its profile. The owed revokes are
// sent by the look at the rooms at once, and again until each lands or its grant expires, so a member whose icebath can't be reached
// now never keeps the room from going. A live room that still reaches members of other icebaths, by a link or a grant revoke owed or
// held for it, is disbanded only while the look at the rooms runs here, as that look is what takes their seats back. What is left of it
// and how many replies the stop reached. A room disbanded before gives what is left of it, its sessions ended again where ending them
// failed the first time. Of a copy, queued for its home. room.ErrOwner refuses a room of this computer the caller does not own
func (v *Verbs) Disband(ctx context.Context, from From, id string) (room.Tombstone, int, error) {
	if copied, ok, err := v.copyOf(ctx, id, true); err != nil {
		return room.Tombstone{}, 0, err
	} else if ok {
		if !copied.Room.Live() {
			return room.Tombstone{Room: copied.Room.ID, Disbanded: copied.Room.Disbanded, Replayed: true}, 0, nil
		}
		if _, err := v.queue(ctx, copied, room.OpDisband, queuedChange{}); err != nil {
			return room.Tombstone{}, 0, err
		}
		return room.Tombstone{Room: copied.Room.ID}, 0, nil
	}
	found, err := v.store.Room(ctx, id, true)
	// A room whose log was removed is disbanded already, which the store tells as what is left of it
	if errors.Is(err, room.ErrExpired) {
		left, err := v.store.Disband(ctx, room.Binding{Room: strings.TrimSpace(id)})
		return left, 0, err
	}
	if err != nil {
		return room.Tombstone{}, 0, err
	}
	stopped := 0
	if found.Live() {
		if found, err = v.own(ctx, found.ID, false); err != nil {
			return room.Tombstone{}, 0, err
		}
		if !v.runtime.Looking() {
			bound, err := v.store.Obligations(ctx, found.ID)
			if err != nil {
				return room.Tombstone{}, 0, err
			}
			if bound {
				return room.Tombstone{}, 0, refuse(room.ErrTransition, "The rooms service is not running in this icebath, so the seats this "+
					"room gave members of other icebaths can't be taken back. Start the rooms service, then disband the room again.")
			}
		}
		if _, stopped, _, err = v.runtime.Halt(ctx, found.Binding(), "disband:"+found.ID); err != nil {
			return room.Tombstone{}, 0, err
		}
	} else if err := v.admits(ctx, found); err != nil {
		return room.Tombstone{}, 0, err
	}
	// The sessions are read before the room goes, as the disband may remove a room the store has no space left to keep
	seats, err := v.store.Sessions(ctx, found.ID)
	if err != nil {
		return room.Tombstone{}, 0, err
	}
	left, err := v.dissolve(ctx, found)
	if err != nil {
		return room.Tombstone{}, 0, err
	}
	v.runtime.Revoking()
	for _, seat := range seats {
		v.end(ctx, found, seat)
	}
	v.pump.Wake()
	return left, stopped, nil
}

// Disbands the room in the store once the grants of its members of other icebaths are owed: of a live room, every grant held for it
// is sent its revoke now, then every link dropped with its grant owed to be revoked and every held grant whose revoke did not land made
// due, then the room disbanded. A grant held for the room in between has the store refuse with ErrHeldGrants, and the room is tried
// again, disbandTries times at most
func (v *Verbs) dissolve(ctx context.Context, found room.Room) (room.Tombstone, error) {
	var err error
	for range disbandTries {
		if found.Live() {
			if _, err = v.runtime.Retained(ctx, found.ID); err != nil {
				return room.Tombstone{}, err
			}
			if _, err = v.store.RetireLinks(ctx, found.ID, true, nil); err != nil {
				return room.Tombstone{}, err
			}
		}
		var left room.Tombstone
		if left, err = v.store.Disband(ctx, found.Binding()); !errors.Is(err, room.ErrHeldGrants) {
			return left, err
		}
	}
	return room.Tombstone{}, err
}

// Ends the session a member of the disbanded room answered in, in the store of the sessions of its profile. A session that is gone
// already is left as it is, and one that could not be ended is told in the log
func (v *Verbs) end(ctx context.Context, found room.Room, seat room.Seat) {
	member, ok := found.Member(seat.Member)
	if !ok || member.Remote() {
		log.Warn().Str("room", found.ID).Str("member", seat.Member).Str("session", seat.Session).
			Msg("A disbanded room's session answers for a member that is not seated here, so it was not ended")
		return
	}
	kept, err := v.host.Store(v.config.In(member.Profile))
	if err == nil {
		err = kept.End(ctx, seat.Session, sessions.EndDisbanded)
	}
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		log.Warn().Str("room", found.ID).Str("member", seat.Member).Str("profile", member.Profile).Str("session", seat.Session).Err(err).
			Msg("A session a member of a disbanded room answered in could not be ended")
	}
}

// What a profile of this computer must be to take a new seat in a room: there, and one Allowed profiles lets sit when it names any. The
// check refuses any other profile in words that say which profiles may sit
func (v *Verbs) eligible() (func(name string) error, error) {
	names, err := v.profiles()
	if err != nil {
		return nil, err
	}
	allowed := v.config.GetStringSlice(roomsconfig.Profiles)
	return func(name string) error {
		switch {
		case !slices.Contains(names, name):
			return refuse(room.ErrInvalid, "There is no profile named %s. Your profiles are in /profiles.", name)
		case len(allowed) > 0 && !slices.Contains(allowed, name):
			return refuse(room.ErrInvalid, "The profile %s can't be seated in a room. Allowed profiles in /settings rooms lists the profiles that "+
				"can: %s.", name, strs.And(allowed))
		}
		return nil
	}, nil
}

// The settings of the room: what it is for, the notes every member reads with each message, and who a message that names nobody goes
// to. A room that never saved settings has the default ones, every member answering each message. A disbanded room whose log is kept is
// read too. Of a copy, the newest settings its log holds. room.ErrOwner refuses a room of this computer the caller does not own
func (v *Verbs) Settings(ctx context.Context, from From, id string) (room.Settings, error) {
	if copied, ok, err := v.copyOf(ctx, id, true); err != nil {
		return room.Settings{}, err
	} else if ok {
		return v.copySettings(ctx, copied)
	}
	found, err := v.store.Room(ctx, id, true)
	if err != nil {
		return room.Settings{}, err
	}
	if err := v.admits(ctx, found); err != nil {
		return room.Settings{}, err
	}
	return v.store.Settings(ctx, found.ID)
}

// The newest settings the log of the copy holds, the default ones when it holds none. The log is read back from its end one window of
// events at a time, so the newest save is found without reading the whole log
func (v *Verbs) copySettings(ctx context.Context, copied room.Replica) (room.Settings, error) {
	for end := copied.Room.Latest; end > 0; {
		from := max(0, end-room.PageLimit)
		var newest *room.Settings
		for after := from; after < end; {
			page, err := v.store.ReplicaEvents(ctx, copied.Room.ID, after, room.PageLimit)
			if err != nil {
				return room.Settings{}, err
			}
			for _, event := range page.Events {
				if said, ok := event.Payload.(room.Settings); ok && event.Seq <= end {
					newest = &said
				}
			}
			if len(page.Events) == 0 || page.Cursor <= after {
				break
			}
			after = page.Cursor
		}
		if newest != nil {
			return *newest, nil
		}
		end = from
	}
	return room.Settings{Routing: room.RoutingEveryone}, nil
}

// Saves the settings of the room under the id of the save, one made for it when empty: what the room is for and the notes every member
// reads, each cleared when empty, and who a message that names nobody goes to, where a nil routing or lead keeps the value the room has.
// A first save of lead routing needs a lead the room seats. A discussion reads the settings saved before its message, so the settings
// apply from the next message. The settings and the event as that id saved them, and true when it saved them before. A copy changes
// its settings at its home
func (v *Verbs) Configure(ctx context.Context, from From, id, event, purpose, notes string, routing, lead *string) (room.Settings,
	room.Event, bool, error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Settings{}, room.Event{}, false, err
	} else if ok {
		return room.Settings{}, room.Event{}, false, refuse(room.ErrAuthority, "%s is hosted by %s, so its settings change there.",
			copied.Room.Name, copied.Label)
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Settings{}, room.Event{}, false, err
	}
	if event = strings.TrimSpace(event); event == "" {
		event = "settings:" + strs.Random(16)
	}
	seated := make([]string, len(found.Members))
	for i, member := range found.Members {
		seated[i] = member.ID
	}
	saved, written, replayed, err := v.store.SaveSettings(ctx, found.Binding(), event, purpose, notes, routing, lead, seated)
	if err != nil {
		return room.Settings{}, room.Event{}, false, err
	}
	if !replayed {
		v.pump.Wake()
	}
	return saved, written, replayed, nil
}

// Replaces the members of the room under the id of the change, one made for it when empty, against the revision of the room the change
// was made from: every member the room seats after the change, in order, two to six as when a room is made. A member that stays keeps
// its seat as it is, whatever became of its profile. A member of another icebath stays, and none is added. A member added is a profile
// of this computer that Allowed profiles lets sit when it names any. The room must have no work going on: no discussion open, no reply
// that is not over, and the outcome of every reply in its log. The room as the change left it, and true when that id changed it so
// before. A copy changes its members at its home
func (v *Verbs) EditMembers(ctx context.Context, from From, id, event string, revision int64, members []room.Member) (room.Room, bool,
	error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Room{}, false, err
	} else if ok {
		return room.Room{}, false, refuse(room.ErrAuthority, "%s is hosted by %s, so its members change there.", copied.Room.Name,
			copied.Label)
	}
	if event = strings.TrimSpace(event); event == "" {
		event = strs.Random(16)
	}
	// A change of the members writes its events under ids of its own, so no other change of the room takes them
	event = "members:" + event
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Room{}, false, err
	}
	var edited room.Room
	var replayed bool
	err = v.runtime.Edit(found.ID, func() error {
		// The room is read again while no preparation of it runs here, so its work is read as the last preparation left it
		found, err := v.own(ctx, found.ID, false)
		if err != nil {
			return err
		}
		earlier, again, err := v.store.Event(ctx, found.ID, event, false)
		if err != nil {
			return err
		}
		var recorded []room.Member
		if said, ok := earlier.Payload.(room.Membership); again && ok {
			recorded = said.Members
		}
		roster, err := v.roster(found, recorded, members)
		if err != nil {
			return err
		}
		// A change sent again is told as it was made whatever goes on in the room, so the work of the room is read for a new change alone
		ready := false
		if !again {
			if ready, err = v.idle(ctx, found.ID); err != nil {
				return err
			}
		}
		edited, replayed, err = v.store.ReplaceMembers(ctx, found.Binding(), event, roster, revision, found.Latest, ready)
		return err
	})
	if err != nil {
		return room.Room{}, false, err
	}
	if !replayed {
		v.pump.Wake()
	}
	return edited, replayed, nil
}

// The members an edit of the room asks for, as the store takes them: each made whole the way the members of a new room are. A member
// whose id the room seats, or that an earlier edit under the same id recorded, keeps its profile whatever became of it, and a member
// added must be eligible like a member of a new room. A member of another icebath the room seats keeps how the room reaches it, which a
// screen does not send back. A member of another icebath the room does not seat is left as given, which the store refuses
func (v *Verbs) roster(found room.Room, recorded, members []room.Member) ([]room.Member, error) {
	eligible, err := v.eligible()
	if err != nil {
		return nil, err
	}
	seats := append(slices.Clone(found.Members), recorded...)
	known, profiles := map[string]bool{}, map[string]bool{}
	for _, seat := range seats {
		known[strings.ToLower(seat.ID)] = true
		if !seat.Remote() {
			profiles[seat.Profile] = true
		}
	}
	proposal := slices.Clone(members)
	for i, member := range proposal {
		if member.Peer == nil {
			continue
		}
		at := slices.IndexFunc(seats, func(seat room.Member) bool {
			given := member.Peer
			return seat.Remote() && strings.EqualFold(seat.ID, strings.TrimSpace(member.ID)) &&
				(given.Installation == "" || given.Installation == seat.Peer.Installation) &&
				(given.Profile == "" || given.Profile == seat.Peer.Profile) && (given.Name == "" || given.Name == seat.Peer.Name)
		})
		if at >= 0 {
			peer := *seats[at].Peer
			proposal[i].Peer = &peer
		}
	}
	seated, err := policy.Seat(proposal, func(name string) error {
		if profiles[name] {
			return nil
		}
		return eligible(name)
	})
	if err != nil {
		return nil, ruled(err)
	}
	for _, member := range seated {
		if !member.Remote() && !known[strings.ToLower(member.ID)] {
			if err := eligible(member.Profile); err != nil {
				return nil, err
			}
		}
	}
	return seated, nil
}

// Whether no work goes on in the room, so its members may change: no discussion open, no reply that is not over, and the outcome of
// every reply that ended in its log
func (v *Verbs) idle(ctx context.Context, id string) (bool, error) {
	shot, err := v.store.Snapshot(ctx, id)
	if err != nil || shot.Thread != "" {
		return false, err
	}
	live, err := v.store.Tasks(ctx, id, room.Queued, room.Running, room.Stopping, room.Indeterminate, room.Deferred)
	if err != nil || len(live) > 0 {
		return false, err
	}
	ended, err := v.store.Tasks(ctx, id, room.Settled, room.Failed, room.Cancelled)
	if err != nil {
		return false, err
	}
	for _, task := range ended {
		if published, err := v.store.Published(ctx, task); err != nil || !published {
			return false, err
		}
	}
	return true, nil
}

func (s *service) Settings(ctx context.Context, request *roomsv1.SettingsRequest) (*roomsv1.SettingsResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	settings, err := s.verbs.Settings(ctx, from, request.GetRoom())
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.SettingsResponse{Settings: toSettings(settings)}, nil
}

func (s *service) Configure(ctx context.Context, request *roomsv1.ConfigureRequest) (*roomsv1.ConfigureResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	saved, event, replayed, err := s.verbs.Configure(ctx, from, request.GetRoom(), request.GetId(), request.GetPurpose(),
		request.GetNotes(), request.Routing, request.Lead)
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.ConfigureResponse{Settings: toSettings(saved), Event: toEvent(event), Existed: replayed}, nil
}

func (s *service) EditMembers(ctx context.Context, request *roomsv1.EditMembersRequest) (*roomsv1.EditMembersResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	edited, replayed, err := s.verbs.EditMembers(ctx, from, request.GetRoom(), request.GetId(), request.GetRevision(),
		fromRoster(request.GetMembers()))
	if err != nil {
		return nil, failure(err)
	}
	shown, err := s.glanced(ctx, from, edited.ID)
	if err != nil {
		return nil, err
	}
	return &roomsv1.EditMembersResponse{Room: shown, Existed: replayed}, nil
}
