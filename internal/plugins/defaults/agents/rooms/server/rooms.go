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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Rooms, the one that changed last first, each with how its work stands at a glance, the disbanded ones whose logs are kept too when
// asked: at most limit of them after the first offset, as many as one list gives for 0, and whether more come after them. The copies kept
// here of rooms other icebaths share with this one come after the rooms of the first list
func (v *Verbs) List(ctx context.Context, from From, disbanded bool, limit, offset int) ([]State, bool, error) {
	if limit == 0 {
		limit = room.PageLimit
	}
	if limit < 1 || limit > room.PageLimit {
		return nil, false, refuse(room.ErrInvalid, "A list of rooms gives between 1 and %d rooms at once.", room.PageLimit)
	}
	authority, err := v.store.Authority(ctx)
	if err != nil {
		return nil, false, err
	}
	// One more than asked tells whether more come, where one list gives that many. Otherwise a second read of the one after them does
	asked := min(limit+1, room.PageLimit)
	listed, err := v.store.List(ctx, disbanded, asked, offset)
	if err != nil {
		return nil, false, err
	}
	more := len(listed) > limit
	if more {
		listed = listed[:limit]
	} else if asked == limit && len(listed) == limit {
		after, err := v.store.List(ctx, disbanded, 1, offset+limit)
		if err != nil {
			return nil, false, err
		}
		more = len(after) > 0
	}
	standings, err := v.store.Standings(ctx)
	if err != nil {
		return nil, false, err
	}
	shares, err := v.store.Shares(ctx, "")
	if err != nil {
		return nil, false, err
	}
	out := make([]State, len(listed))
	for i, found := range listed {
		standing := standings[found.ID]
		out[i] = State{Room: found, Here: found.Authority == authority, Standing: standing}
		for _, share := range shares {
			if share.Room == found.ID {
				out[i].Shares = append(out[i].Shares, share)
			}
		}
		// Why the preparation of a stalled room failed is read of the rooms that stalled alone
		if standing.Stalled {
			if out[i].Stall, err = v.store.Stalled(ctx, found.ID); err != nil {
				return nil, false, err
			}
		}
	}
	if offset == 0 {
		replicas, err := v.store.Replicas(ctx, disbanded)
		if err != nil {
			return nil, false, err
		}
		for _, copied := range replicas {
			state, err := v.replicaState(ctx, copied, false)
			if err != nil {
				return nil, false, err
			}
			out = append(out, state)
		}
	}
	return out, more, nil
}

// The room of the id with how its work stands, a disbanded one whose log is kept too when asked: every reply by standing, the replies
// not over, the approvals they wait on, the stall of its preparation, whether some icebath runs it, how its last discussion stands for
// letting it go on, how it reaches its members of other icebaths and the peers it is shared with. Of a copy of a room another icebath
// hosts, how its home last told it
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
// read gives for 0, of a disbanded room whose log is kept too when asked. Of a copy, as far as it is kept here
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
	if newest {
		found, err := v.store.Room(ctx, id, disbanded)
		if err != nil {
			return room.Page{}, err
		}
		after = max(0, found.Latest-int64(limit))
	}
	return v.store.Events(ctx, id, after, limit, disbanded)
}

// Makes a room hosted here that seats profiles of this computer, each one Allowed profiles lets sit when it names any, and profiles of
// other icebaths, each seated at its peer first. The room that is there already and false when it is the same one. A member of another
// icebath that can't be seated, or reached at the address its icebath gives, refuses the room, the seats given for it handed back
func (v *Verbs) Create(ctx context.Context, from From, spec room.Spec) (room.Room, bool, error) {
	names, err := v.profiles()
	if err != nil {
		return room.Room{}, false, err
	}
	allowed := v.config.GetStringSlice(roomsconfig.Profiles)
	if strings.TrimSpace(spec.ID) == "" {
		spec.ID = room.NewID()
	}
	invited, err := v.invite(ctx, from, spec)
	if err != nil {
		return room.Room{}, false, err
	}
	members, err := policy.Seat(invited.members, func(name string) error {
		switch {
		case !slices.Contains(names, name):
			return refuse(room.ErrInvalid, "There is no profile named %s. Your profiles are in /profiles.", name)
		case len(allowed) > 0 && !slices.Contains(allowed, name):
			return refuse(room.ErrInvalid, "The profile %s can't be seated in a room. Allowed profiles in /settings rooms lists the profiles that "+
				"can: %s.", name, strs.And(allowed))
		}
		return nil
	})
	if err != nil {
		invited.handBack(ctx)
		return room.Room{}, false, ruled(err)
	}
	made, fresh, err := v.store.Create(ctx, room.Spec{ID: spec.ID, Name: spec.Name, Members: members})
	if err != nil {
		invited.handBack(ctx)
		return room.Room{}, false, err
	}
	if err := invited.keep(ctx, v.store, made); err != nil {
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

// Disbands the room for good: its work stopped, the grants of its members of other icebaths handed back, the room disbanded, and every
// session its members answered in ended in the store of the sessions of its profile. What is left of it and how many replies the stop
// reached. A room disbanded before gives what is left of it, its sessions ended again where ending them failed the first time. Of a copy,
// queued for its home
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
		if _, stopped, _, err = v.runtime.Halt(ctx, found.Binding(), "disband:"+found.ID); err != nil {
			return room.Tombstone{}, 0, err
		}
	}
	// The sessions are read before the room goes, as the disband may remove a room the store has no space left to keep
	seats, err := v.store.Sessions(ctx, found.ID)
	if err != nil {
		return room.Tombstone{}, 0, err
	}
	left, err := v.store.Disband(ctx, found.Binding())
	if err != nil {
		return room.Tombstone{}, 0, err
	}
	if !left.Replayed {
		v.runtime.Unseat(context.WithoutCancel(ctx), found)
	}
	for _, seat := range seats {
		v.end(ctx, found, seat)
	}
	v.pump.Wake()
	return left, stopped, nil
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
		err = kept.End(ctx, seat.Session, "room disbanded")
	}
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		log.Warn().Str("room", found.ID).Str("member", seat.Member).Str("profile", member.Profile).Str("session", seat.Session).Err(err).
			Msg("A session a member of a disbanded room answered in could not be ended")
	}
}
