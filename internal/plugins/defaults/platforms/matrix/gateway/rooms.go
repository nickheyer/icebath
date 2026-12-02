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

	"github.com/nickheyer/icebath/v2/internal/gateway"
	matrixconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
)

// What is known of a room
type facts struct {
	// People in it, zero when that could not be read
	people int
	// What it is called: its name, else its address, else in a room of two the other person's name
	title string
	// It has a name of its own
	named bool
}

// What the homeserver tells of a room, kept until the sync tells of a change of its name, its address or its people. What could not be
// read in full is asked again the next time
func (a *account) about(ctx context.Context, room id.RoomID) facts {
	a.mu.Lock()
	known, ok := a.rooms[room]
	a.mu.Unlock()
	if ok {
		return known
	}
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	// Who is in the room is read from what the sync told, and asked of the homeserver where it told nothing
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

// The room as a chat of the app: a direct chat where it has two people at most, or where the account's m.direct names it and it has no
// name of its own, a chat of several people otherwise; titled by what it is called, and part of the server its id names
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

// Lets go of what is known of a room, as the sync told of a change of it
func (a *account) forget(room id.RoomID) {
	a.mu.Lock()
	delete(a.rooms, room)
	a.mu.Unlock()
}

// Takes the rooms the account's m.direct names as its direct chats, as the homeserver keeps them for every app of the account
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

// What the sync tells of the people of a room: what is known of the room changes, and an invitation of the account is taken up in the
// background where the profile has it join rooms and lets the person who invited it in, as a join may take a while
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
			Msg("An invitation from someone the profile does not let in was left alone")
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

// Joins a room the account was invited to, within a minute. One no server of it can be reached for any more is left, which declines the
// invitation, and one its inviter called a direct chat is kept as one in the account's m.direct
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
			a.link.Log().Warn().Stringer("room", room).Err(err).Msg("An invitation to a room nobody can reach could not be declined")
			return
		}
		a.link.Log().Info().Stringer("room", room).Msg("An invitation to a room nobody can reach was declined")
	default:
		a.link.Log().Warn().Stringer("room", room).Err(err).Msg("A room the account was invited to could not be joined")
	}
}

// Whether a join failed as no server of the room can be reached, such as for a room everyone left: no later try mends that
func dead(err error) bool {
	said := strings.ToLower(err.Error())
	return errors.Is(err, mautrix.MNotFound) || strings.Contains(said, "no known servers") || strings.Contains(said, "no servers") ||
		strings.Contains(said, "room not found")
}

// Keeps the room in the account's m.direct as its direct chat with the person, as the apps of Matrix do with a chat they start as one
func (a *account) chose(ctx context.Context, room id.RoomID, person id.UserID) {
	chats := event.DirectChatsEventContent{}
	if err := a.client.GetAccountData(ctx, event.AccountDataDirectChats.Type, &chats); err != nil && !errors.Is(err, mautrix.MNotFound) {
		a.link.Log().Warn().Err(err).Msg("The direct chats of the account could not be read")
		return
	}
	if chats == nil {
		chats = event.DirectChatsEventContent{}
	}
	if !slices.Contains(chats[person], room) {
		chats[person] = append(chats[person], room)
		if err := a.client.SetAccountData(ctx, event.AccountDataDirectChats.Type, chats); err != nil {
			a.link.Log().Warn().Stringer("room", room).Err(err).Msg("A direct chat could not be kept in the account's m.direct")
			return
		}
	}
	a.mu.Lock()
	a.direct[room] = true
	a.mu.Unlock()
}

// Notes, of each room the sync tells of, when the account joined it, as the sync after a join brings the room's last events along and
// what the room held before is its history. A join that only changes the account's name or picture is no arrival
func (a *account) entered(_ context.Context, told *mautrix.RespSync, _ string) bool {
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

// Whether an event of a room was written before the account could read it there: before it connected, where the first sync of the
// connection brings it with nothing to go on from or the profile skips what it missed, or before the account joined the room
func (a *account) history(ctx context.Context, evt *event.Event) bool {
	at := time.UnixMilli(evt.Timestamp)
	a.mu.Lock()
	joined := a.joined[evt.RoomID]
	a.mu.Unlock()
	batch, synced := ctx.Value(mautrix.SyncTokenContextKey).(string)
	return a.missed && synced && batch == a.first && at.Before(a.since) || at.Before(joined)
}

// Whether the account takes part in the thread under the message: it wrote that message or wrote in the thread, as it saw itself do or
// as the homeserver tells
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

// Keeps whether the account takes part in the thread under the message
func (a *account) took(root id.EventID, in bool) {
	a.mu.Lock()
	a.threads.put(root, in)
	a.mu.Unlock()
}

// The name a person goes by in a room, else the name of their account
func (a *account) named(ctx context.Context, room id.RoomID, user id.UserID) string {
	if a.client.StateStore != nil {
		if member, err := a.client.StateStore.TryGetMember(ctx, room, user); err == nil && member != nil && member.Displayname != "" {
			return member.Displayname
		}
	}
	return user.Localpart()
}

// What the homeserver tells of a room the account is in: its name, and whether it is a direct chat
func (a *account) Describe(ctx context.Context, chat string) (gateway.Chat, error) {
	room := id.RoomID(strings.TrimSpace(chat))
	if !strings.HasPrefix(string(room), "!") {
		return gateway.Chat{}, gateway.Refuse(errors.New("A room of Matrix is named by its id, which starts with !."))
	}
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	if _, err := a.client.JoinedMembers(asking, room); err != nil {
		return gateway.Chat{}, settled(err)
	}
	a.forget(room)
	return a.place(asking, room), nil
}

// The rooms the account is in
func (a *account) Chats(ctx context.Context) ([]gateway.Chat, error) {
	joined, err := a.client.JoinedRooms(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]gateway.Chat, 0, len(joined.JoinedRooms))
	for _, room := range joined.JoinedRooms {
		out = append(out, a.place(ctx, room))
	}
	return out, nil
}
