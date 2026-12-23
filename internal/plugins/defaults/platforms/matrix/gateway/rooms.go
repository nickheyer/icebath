package gateway

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	matrixconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
)

// Cached metadata for a Matrix room.
type facts struct {
	// Joined/invited member count (0 if unknown).
	people int
	// Display title derived from room name, canonical alias, or DM peer name.
	title string
	// True when the room has an explicit m.room.name event.
	named bool
}

// about returns cached room metadata or queries the homeserver if incomplete.
func (a *account) about(ctx context.Context, room id.RoomID) facts {
	a.mu.Lock()
	known, ok := a.rooms[room]
	a.mu.Unlock()
	if ok {
		return known
	}
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	// Read members from local state store first, falling back to the homeserver.
	people, _ := a.keys.state.GetRoomJoinedOrInvitedMembers(asking, room)
	if len(people) == 0 {
		if joined, err := a.client.JoinedMembers(asking, room); err == nil {
			for user := range joined.Joined {
				people = append(people, user)
			}
		}
	}
	known.people = len(people)
	whole := known.people > 0
	var name event.RoomNameEventContent
	switch err := a.client.StateEvent(asking, room, event.StateRoomName, "", &name); {
	case err == nil && strings.TrimSpace(name.Name) != "":
		known.title, known.named = strings.TrimSpace(name.Name), true
	case err != nil && !errors.Is(err, mautrix.MNotFound):
		whole = false
	}
	if known.title == "" {
		var alias event.CanonicalAliasEventContent
		switch err := a.client.StateEvent(asking, room, event.StateCanonicalAlias, "", &alias); {
		case err == nil:
			known.title = string(alias.Alias)
		case !errors.Is(err, mautrix.MNotFound):
			whole = false
		}
	}
	if known.title == "" && len(people) <= 2 {
		for _, user := range people {
			if user != a.client.UserID {
				known.title = a.named(asking, room, user)
			}
		}
	}
	if whole {
		a.mu.Lock()
		a.rooms[room] = known
		a.mu.Unlock()
	}
	return known
}

// place builds a gateway.Chat for room, classifying 1-to-1 and unnamed m.direct rooms as direct chats.
func (a *account) place(ctx context.Context, room id.RoomID) gateway.Chat {
	known := a.about(ctx, room)
	a.mu.Lock()
	direct := a.direct[room]
	a.mu.Unlock()
	place := gateway.Chat{ID: string(room), Kind: gateway.Group, Title: known.title}
	if _, server, ok := strings.Cut(string(room), ":"); ok {
		place.Scope = server
	}
	if known.people > 0 && known.people <= 2 || direct && !known.named {
		place.Kind = gateway.Direct
	}
	return place
}

// forget invalidates cached metadata for room.
func (a *account) forget(room id.RoomID) {
	a.mu.Lock()
	delete(a.rooms, room)
	a.mu.Unlock()
}

// directs updates the set of room IDs listed in m.direct account data.
func (a *account) directs(chats *event.DirectChatsEventContent) {
	direct := map[id.RoomID]bool{}
	if chats != nil {
		for _, ids := range *chats {
			for _, room := range ids {
				direct[room] = true
			}
		}
	}
	a.mu.Lock()
	a.direct = direct
	a.mu.Unlock()
}

// member invalidates room caches and auto-joins authorized invitations in the background.
func (a *account) member(evt *event.Event) {
	a.forget(evt.RoomID)
	member := evt.Content.AsMember()
	if member.Membership != event.MembershipInvite || evt.GetStateKey() != string(a.client.UserID) ||
		!a.link.Config.GetBool(matrixconfig.AutoJoin) {
		return
	}
	room, inviter, direct := evt.RoomID, evt.Sender, member.IsDirect
	place := gateway.Chat{ID: string(room), Kind: gateway.Group}
	if direct {
		place.Kind = gateway.Direct
	}
	person := gateway.Person{ID: string(inviter), Name: a.named(a.running, room, inviter), Aliases: []string{inviter.Localpart()}}
	if !a.link.Lets(place, person) {
		a.link.Log().Info().Stringer("room", room).Stringer("inviter", inviter).
			Msg("Ignored room invitation from unauthorized sender")
		return
	}
	a.mu.Lock()
	busy := a.joining[room]
	a.joining[room] = true
	a.mu.Unlock()
	if busy {
		return
	}
	a.background(func(ctx context.Context) {
		a.join(ctx, room, inviter, direct)
		a.mu.Lock()
		delete(a.joining, room)
		a.mu.Unlock()
	})
}

// join accepts an invited room, declining dead invitations and recording direct rooms in m.direct.
func (a *account) join(ctx context.Context, room id.RoomID, inviter id.UserID, direct bool) {
	joining, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	_, err := a.client.JoinRoomByID(joining, room)
	switch {
	case err == nil:
		if direct && inviter != "" {
			a.chose(joining, room, inviter)
		}
	case ctx.Err() != nil:
	case dead(err):
		if _, err := a.client.LeaveRoom(joining, room); err != nil {
			a.link.Log().Warn().Stringer("room", room).Err(err).Msg("Failed to decline invitation to unreachable room")
			return
		}
		a.link.Log().Info().Stringer("room", room).Msg("Declined invitation to unreachable room")
	default:
		a.link.Log().Warn().Stringer("room", room).Err(err).Msg("Failed to join invited room")
	}
}

// dead reports whether a join error indicates the room no longer exists on any reachable server.
func dead(err error) bool {
	said := strings.ToLower(err.Error())
	return errors.Is(err, mautrix.MNotFound) || strings.Contains(said, "no known servers") || strings.Contains(said, "no servers") ||
		strings.Contains(said, "room not found")
}

// chose adds room to m.direct account data for person.
func (a *account) chose(ctx context.Context, room id.RoomID, person id.UserID) {
	chats := event.DirectChatsEventContent{}
	if err := a.client.GetAccountData(ctx, event.AccountDataDirectChats.Type, &chats); err != nil && !errors.Is(err, mautrix.MNotFound) {
		a.link.Log().Warn().Err(err).Msg("Failed to read m.direct account data")
		return
	}
	if chats == nil {
		chats = event.DirectChatsEventContent{}
	}
	if !slices.Contains(chats[person], room) {
		chats[person] = append(chats[person], room)
		if err := a.client.SetAccountData(ctx, event.AccountDataDirectChats.Type, chats); err != nil {
			a.link.Log().Warn().Stringer("room", room).Err(err).Msg("Failed to update m.direct account data")
			return
		}
	}
	a.mu.Lock()
	a.direct[room] = true
	a.mu.Unlock()
}

// entered records join timestamps for newly joined rooms so earlier timeline events are treated as history.
func (a *account) entered(ctx context.Context, told *mautrix.RespSync, since string) bool {
	// Report startup drops counted while the previous batch was dispatched.
	a.report()
	defer a.caughtUp(ctx, told, since)
	for room, data := range told.Rooms.Join {
		if data == nil {
			continue
		}
		for _, evt := range data.Timeline.Events {
			if evt == nil || evt.Type.Type != event.StateMember.Type || evt.GetStateKey() != string(a.client.UserID) {
				continue
			}
			if now, _ := evt.Content.Raw["membership"].(string); now != string(event.MembershipJoin) {
				continue
			}
			if before := evt.Unsigned.PrevContent; before != nil {
				if was, _ := before.Raw["membership"].(string); was == string(event.MembershipJoin) {
					continue
				}
			}
			a.mu.Lock()
			a.joined[room] = time.UnixMilli(evt.Timestamp)
			a.mu.Unlock()
		}
	}
	return true
}

// history reports whether evt predates our join, or belongs to the first sync batch of this connection and predates startup without
// being selected for catch-up replay. Startup drops are counted for the skip report.
func (a *account) history(ctx context.Context, evt *event.Event) bool {
	at := time.UnixMilli(evt.Timestamp)
	a.mu.Lock()
	joined := a.joined[evt.RoomID]
	a.mu.Unlock()
	if at.Before(joined) {
		return true
	}
	a.catch.mu.Lock()
	first := a.first
	a.catch.mu.Unlock()
	batch, synced := ctx.Value(mautrix.SyncTokenContextKey).(string)
	if !synced || batch != first || !at.Before(a.since) || a.catch.take(evt.ID) {
		return false
	}
	a.catch.skip(time.Since(at))
	return true
}

// engaged reports whether this account has participated in the thread rooted at root.
func (a *account) engaged(ctx context.Context, room id.RoomID, root id.EventID) bool {
	a.mu.Lock()
	in, known := a.threads.get(root)
	a.mu.Unlock()
	if known {
		return in
	}
	if in = a.ours(root); !in {
		first := a.find(ctx, room, root)
		if first == nil {
			return false
		}
		in = first.Sender == a.client.UserID || first.Unsigned.Relations.GetThread().GetCurrentUserParticipated()
	}
	a.took(root, in)
	return in
}

// took records thread participation status for root.
func (a *account) took(root id.EventID, in bool) {
	a.mu.Lock()
	a.threads.put(root, in)
	a.mu.Unlock()
}

// named returns the user's room display name, falling back to their localpart.
func (a *account) named(ctx context.Context, room id.RoomID, user id.UserID) string {
	if a.client.StateStore != nil {
		if member, err := a.client.StateStore.TryGetMember(ctx, room, user); err == nil && member != nil && member.Displayname != "" {
			return member.Displayname
		}
	}
	return user.Localpart()
}

// Describe returns chat metadata for a joined Matrix room ID.
func (a *account) Describe(ctx context.Context, chat string) (gateway.Chat, error) {
	room := id.RoomID(strings.TrimSpace(chat))
	if !strings.HasPrefix(string(room), "!") {
		return gateway.Chat{}, gateway.Refuse(errors.New("Invalid Matrix room ID (must start with !)."))
	}
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	if _, err := a.client.JoinedMembers(asking, room); err != nil {
		return gateway.Chat{}, settled(err)
	}
	a.forget(room)
	return a.place(asking, room), nil
}

// Chats lists all joined Matrix rooms.
