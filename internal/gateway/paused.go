package gateway

import (
	"cmp"
	"context"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What holds the messages of the chats of a profile while icebath is paused, the emergency stop: what the chats of the profile are told and
// since when the stop holds; an empty notice while nothing holds them
type Hold func(profile string) (notice string, since time.Time)

// What holds the messages of the chats, and the chats told of each stop by when it was put in force
type paused struct {
	mu   sync.Mutex
	hold Hold
	told map[string]time.Time
}

// Hands over what holds the messages of the chats while icebath is paused
func (g *Gateway) Holding(hold Hold) {
	g.paused.mu.Lock()
	defer g.paused.mu.Unlock()
	g.paused.hold = hold
}

// Whether the message is held by a stop of icebath that holds the profile of the chat, its files let go and the chat told the notice the
// first time for that stop; false while nothing holds it
func (g *Gateway) pausing(ctx context.Context, link *Link, message Message) bool {
	g.paused.mu.Lock()
	hold := g.paused.hold
	g.paused.mu.Unlock()
	if hold == nil {
		return false
	}
	notice, since := hold(link.Config.Profile())
	if notice == "" {
		return false
	}
	discard(message.Files)
	key := link.Platform.Name + "\x00" + link.Config.Profile() + "\x00" + message.Chat.ID + "\x00" + message.Chat.Thread
	g.paused.mu.Lock()
	if g.paused.told == nil {
		g.paused.told = map[string]time.Time{}
	}
	told := g.paused.told[key].Equal(since)
	g.paused.told[key] = since
	g.paused.mu.Unlock()
	if told {
		return true
	}
	if err := g.reply(ctx, link, message, notice, false); err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("A chat was not told that icebath is paused")
	}
	return true
}

// Who wrote the message, as a person reads it beside what they did: their name in the app and the app
func writer(link *Link, from Person) string {
	return cmp.Or(from.Name, strs.First(from.Aliases), from.ID, "someone") + " on " + link.Platform.Title
}
