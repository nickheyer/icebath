package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	roomsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/files"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// paging is one room of a List page: a room this icebath keeps, or a copy of a room another icebath hosts.
type paging struct {
	found  room.Room
	copied *room.Replica
}

// List returns one page of the rooms visible to the caller. Live rooms kept here come first, then live copies of rooms other icebaths
// host, then, when disbanded is set, disbanded rooms kept here and disbanded copies. Each group is ordered by latest change, newest
// first. It also reports whether more rooms follow the page.
func (v *Verbs) List(ctx context.Context, from From, disbanded bool, limit, offset int) ([]State, bool, error) {
	if limit == 0 {
		limit = room.PageLimit
	}
	if limit < 1 || limit > room.PageLimit {
		return nil, false, refuse(room.ErrInvalid, "Room list limit must be between 1 and %d.", room.PageLimit)
	}
	if offset < 0 {
		return nil, false, refuse(room.ErrInvalid, "Room list offset must be zero or greater.")
	}
	authority, err := v.store.Authority(ctx)
	if err != nil {
		return nil, false, err
	}
	// Count visible rooms across the groups in list order to fill the requested page.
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
	var page []paging
	kept := false
	for _, gone := range []bool{false, true} {
		if gone && !disbanded || more {
			break
		}
		if err := v.owned(ctx, gone, func(found room.Room) bool {
			if found.Live() == gone {
				return true
			}
			return paged(func() { page, kept = append(page, paging{found: found}), true })
		}); err != nil {
			return nil, false, err
		}
		if more {
			break
		}
		replicas, err := v.store.Replicas(ctx, gone)
		if err != nil {
			return nil, false, err
		}
		for _, copied := range replicas {
			if copied.Room.Live() == gone || !server.Reaches(ctx, copied.Profile) {
				continue
			}
			if !paged(func() { page = append(page, paging{found: copied.Room, copied: &copied}) }) {
				break
			}
		}
	}
	var standings map[string]room.Standing
	var shares []room.Share
	if kept {
		if standings, err = v.store.Standings(ctx); err != nil {
			return nil, false, err
		}
		if shares, err = v.store.Shares(ctx, ""); err != nil {
			return nil, false, err
		}
	}
	out := make([]State, 0, len(page))
	for _, entry := range page {
		if entry.copied != nil {
			state, err := v.replicaState(ctx, *entry.copied, false)
			if err != nil {
				return nil, false, err
			}
			out = append(out, state)
			continue
		}
		found := entry.found
		standing := standings[found.ID]
		state := State{Room: found, Here: found.Authority == authority, Standing: standing}
		for _, share := range shares {
			if share.Room == found.ID {
				state.Shares = append(state.Shares, share)
			}
		}
		// Load stall details only for rooms marked as stalled.
		if standing.Stalled {
			if state.Stall, err = v.store.Stalled(ctx, found.ID); err != nil {
				return nil, false, err
			}
		}
		out = append(out, state)
	}
	return out, more, nil
}

// State returns full room state, active tasks, pending approvals, stall info, lease status, pause state, links, and shares.
// Returns room.ErrOwner if the caller does not own a local room.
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
	// Disbanded rooms cannot have a paused discussion.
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
	if state.Here {
		state.Activity = v.runtime.Activity(found.ID)
	}
	if found.Live() {
		if state.Settings, err = v.store.Settings(ctx, found.ID); err != nil {
			return State{}, err
		}
	}
	return state, nil
}

// Log returns up to limit events after seq (or the newest limit events if newest is true), optionally for disbanded rooms.
// Returns room.ErrOwner if the caller does not own a local room.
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

// Create provisions a new locally hosted room owned by the caller, reserving any remote peer seats first.
// Re-creating an existing owned room with the same ID returns it with fresh=false; seat or ownership failures release reserved seats.
func (v *Verbs) Create(ctx context.Context, from From, spec room.Spec) (room.Room, bool, error) {
	eligible, err := v.eligible(ctx)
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
	// Prevent creating a local room with the ID of an existing replica.
	if copied, ok, err := v.copyOf(ctx, spec.ID, true); err != nil {
		return room.Room{}, false, err
	} else if ok {
		return room.Room{}, false, refuse(room.ErrRoomTaken, "Room ID %s belongs to %s, shared by %s. Choose a different ID.",
			strings.TrimSpace(spec.ID), copied.Room.Name, copied.Label)
	}
	// Fence the ownership claim on the existing room epoch (or epoch 1 if absent) so repeated creates remain idempotent.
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
			err = refuse(room.ErrOwner, "Room ID %s belongs to a room you do not own. Choose a different ID.", strings.TrimSpace(spec.ID))
		}
		return room.Room{}, false, besides(err, invited.handBack(ctx, v.runtime, spec.ID))
	}
	if err := invited.keep(ctx, v.runtime, v.store, made); err != nil {
		return room.Room{}, false, err
	}
	return made, fresh, nil
}

// Rename updates a live room's name idempotently under event (generated if empty), or queues the rename for a replica's host.
func (v *Verbs) Rename(ctx context.Context, from From, id, name, event string) (room.Room, room.Event, bool, error) {
	if event = strings.TrimSpace(event); event == "" {
		event = "rename:" + strs.Random(16)
	}
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Room{}, room.Event{}, false, err
	} else if ok {
		if strings.TrimSpace(name) == "" {
			return room.Room{}, room.Event{}, false, refuse(room.ErrInvalid, "Room names must be 1 to %d characters.", room.MaxName)
		}
		if _, err := v.queueOnce(ctx, copied, room.OpRename, event, queuedChange{Name: strings.TrimSpace(name),
			Event: event}); err != nil {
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

// disbandTries is the retry limit when held grants race with Disband.
const disbandTries = 3

// Disband permanently stops room work, waits for the stopped replies to end, queues remote seat revocations, disbands the room, and
// ends local member sessions. Refuses live rooms with remote obligations unless the rooms service is running, and rooms whose replies
// are still stopping when the wait ends; for replicas, queues disband for the host.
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
	// Treat expired rooms as already disbanded.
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
				return room.Tombstone{}, 0, refuse(room.ErrTransition, "The rooms service is not running, so remote member seats cannot be "+
					"revoked. Start it with /services up rooms and try again.")
			}
		}
		if _, stopped, _, err = v.runtime.HaltAll(ctx, found.Binding(), "disband:"+found.ID); err != nil {
			return room.Tombstone{}, 0, err
		}
		if err := v.drained(ctx, found); err != nil {
			return room.Tombstone{}, 0, err
		}
	} else if err := v.admits(ctx, found); err != nil {
		return room.Tombstone{}, 0, err
	}
	// Load member sessions before disbanding in case pruning removes the room.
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
	// Every reply has ended, so no member reads the files staged for the room any more.
	if err := files.Drop(v.config, found.ID); err != nil {
		log.Warn().Str("room", found.ID).Err(err).Msg("Failed to remove reply files staged for a disbanded room")
	}
	v.pump.Wake()
	return left, stopped, nil
}

// disbandWait bounds how long Disband waits for the replies it stopped to end before it refuses and leaves the room in place.
const disbandWait = 10 * time.Second

// drained waits until no reply of the room runs, stops, or has an unknown outcome, so a disbanded room leaves no member run behind and
// its member sessions end after their last reply. It wakes on every change to the rooms database, including those other icebath
// processes write, and refuses when replies are still stopping once disbandWait passes.
func (v *Verbs) drained(ctx context.Context, found room.Room) error {
	timer := time.NewTimer(disbandWait)
	defer timer.Stop()
	v.runtime.Wake()
	for {
		changes := v.store.Changes()
		left, err := v.store.Tasks(ctx, found.ID, room.Running, room.Stopping, room.Indeterminate)
		if err != nil {
			return err
		}
		if len(left) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changes:
		case <-timer.C:
			names := make([]string, 0, len(left))
			for _, task := range left {
				member, seated := found.Member(task.Work.Member)
				switch {
				case seated && member.Handle != "":
					names = append(names, "@"+member.Handle)
				default:
					names = append(names, task.Work.Member)
				}
			}
			stopping := strs.And(slices.Compact(slices.Sorted(slices.Values(names))))
			if !v.runtime.Looking() {
				return refuse(room.ErrTransition, "Replies from %s in %s are still stopping, and the rooms service is not running in this "+
					"icebath to finish them. Start it with /services up rooms, then run /rooms disband %s again.", stopping, found.Name, found.ID)
			}
			return refuse(room.ErrTransition, "Replies from %s in %s are still stopping. Run /rooms disband %s again once they stop.",
				stopping, found.Name, found.ID)
		}
	}
}

// dissolve revokes held grants, retires remote links with owed revocations, and disbands the room, retrying up to disbandTries on ErrHeldGrants.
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

// end terminates a local member's session for a disbanded room and logs unexpected errors.
func (v *Verbs) end(ctx context.Context, found room.Room, seat room.Seat) {
	member, ok := found.Member(seat.Member)
	if !ok || member.Remote() {
		log.Warn().Str("room", found.ID).Str("member", seat.Member).Str("session", seat.Session).
			Msg("Skipped ending disbanded room session for non-local member")
		return
	}
	kept, err := v.host.Store(v.config.In(member.Profile))
	if err == nil {
		err = kept.End(ctx, seat.Session, sessions.EndDisbanded)
	}
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		log.Warn().Str("room", found.ID).Str("member", seat.Member).Str("profile", member.Profile).Str("session", seat.Session).Err(err).
			Msg("Failed to end session for disbanded room member")
	}
}

// eligible returns a validator ensuring local profiles exist, are permitted by the allowed-profiles setting, and are reached by the
// request's connection, so a ticket for one profile never seats another profile's agent.
func (v *Verbs) eligible(ctx context.Context) (func(name string) error, error) {
	names, err := v.profiles()
	if err != nil {
		return nil, err
	}
	allowed := v.config.GetStringSlice(roomsconfig.Profiles)
	return func(name string) error {
		switch {
		case !slices.Contains(names, name):
			return refuse(room.ErrInvalid, "Profile %s does not exist. Check /profiles.", name)
		case len(allowed) > 0 && !slices.Contains(allowed, name):
			return refuse(room.ErrInvalid, "Profile %s cannot be added to a room. The setting %s allows only %s. Change it with "+
				"/settings %s.", name, roomsconfig.Profiles, strs.And(allowed), roomsconfig.Profiles)
		case !server.Reaches(ctx, name):
			return refuse(room.ErrInvalid, "This connection cannot act for profile %s, so it cannot seat it in a room.", name)
		}
		return nil
	}, nil
}

// Settings returns the room's purpose, notes, and routing policy (or defaults if unset), including disbanded rooms and replicas.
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

// copySettings scans a replica's log backward in pages to find the latest Settings event.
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

// Configure updates a locally hosted room's purpose, notes, and routing settings idempotently under event.
func (v *Verbs) Configure(ctx context.Context, from From, id, event, purpose, notes string, routing, lead *string) (room.Settings,
	room.Event, bool, error) {
	if event = strings.TrimSpace(event); event == "" {
		event = "settings:" + strs.Random(16)
	}
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Settings{}, room.Event{}, false, err
	} else if ok {
		return v.configureCopy(ctx, copied, event, purpose, notes, routing, lead)
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Settings{}, room.Event{}, false, err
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

// configureCopy queues a settings change for the icebath hosting a replica and returns the settings it asks for. The host applies it
// with the routing and lead it holds when the change arrives wherever routing or lead is nil.
func (v *Verbs) configureCopy(ctx context.Context, copied room.Replica, event, purpose, notes string, routing, lead *string) (room.Settings,
	room.Event, bool, error) {
	asked, err := v.copySettings(ctx, copied)
	if err != nil {
		return room.Settings{}, room.Event{}, false, err
	}
	asked.Purpose, asked.Notes = purpose, notes
	if routing != nil {
		asked.Routing = strings.ToLower(strings.TrimSpace(*routing))
	}
	if lead != nil {
		asked.Lead = strings.TrimSpace(*lead)
	}
	switch {
	case asked.Routing != room.RoutingEveryone && asked.Routing != room.RoutingLead && asked.Routing != room.RoutingAuto:
		return room.Settings{}, room.Event{}, false, refuse(room.ErrInvalid, "Routing mode must be everyone, lead, or auto.")
	case asked.Routing == room.RoutingLead && !slices.ContainsFunc(copied.Room.Members, func(member room.Member) bool {
		return member.ID == asked.Lead
	}):
		return room.Settings{}, room.Event{}, false, refuse(room.ErrInvalid, "Lead must be an active member of this room.")
	case asked.Routing != room.RoutingLead:
		asked.Lead = ""
	}
	if _, err := v.queueOnce(ctx, copied, room.OpConfigure, event, queuedChange{Event: event, Purpose: purpose, Notes: notes,
		Routing: routing, Lead: lead}); err != nil {
		return room.Settings{}, room.Event{}, false, err
	}
	return asked, room.Event{Room: copied.Room.ID, ID: event, Payload: asked}, false, nil
}

// EditMembers replaces a live room's roster against revision while the room is idle; local additions must pass profile eligibility.
func (v *Verbs) EditMembers(ctx context.Context, from From, id, event string, revision int64, members []room.Member) (room.Room, bool,
	error) {
	if event = strings.TrimSpace(event); event == "" {
		event = strs.Random(16)
	}
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Room{}, false, err
	} else if ok {
		if _, err := v.queueOnce(ctx, copied, room.OpMembers, event, queuedChange{Event: event, Revision: revision,
			Members: members}); err != nil {
			return room.Room{}, false, err
		}
		return copied.Room, false, nil
	}
	// Prefix event IDs so membership updates cannot collide with other room mutations.
	event = "members:" + event
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Room{}, false, err
	}
	var edited room.Room
	var replayed bool
	err = v.runtime.Edit(found.ID, func() error {
		// Re-read the room inside the edit lock after any in-flight preparation finishes.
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
		roster, err := v.roster(ctx, found, recorded, members)
		if err != nil {
			return err
		}
		// Replayed edits return the recorded result regardless of current room activity.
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

// roster validates and normalizes a proposed member list, preserving existing profiles and remote peer details for current members.
func (v *Verbs) roster(ctx context.Context, found room.Room, recorded, members []room.Member) ([]room.Member, error) {
	eligible, err := v.eligible(ctx)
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

// idle reports whether the room has no open thread, no active tasks, and no unpublished task results.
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
	return &roomsv1.ConfigureResponse{Settings: toSettings(saved), Event: toEvent(lang.Of(ctx), event), Existed: replayed}, nil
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
