package gateway

import (
	"cmp"
	"context"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Hold reports whether profile is paused, returning a notice and pause timestamp (empty notice when active).
type Hold func(profile string) (notice string, since time.Time)

// paused tracks the emergency-stop Hold callback and per-chat notification timestamps.
type paused struct {
	mu   sync.Mutex
	hold Hold
	told map[string]time.Time
}

// Holding registers the emergency-stop Hold callback.
func (g *Gateway) Holding(hold Hold) {
	g.paused.mu.Lock()
	defer g.paused.mu.Unlock()
	g.paused.hold = hold
}

// pausing drops incoming files and notifies the chat once per pause period if its profile is held, returning true if paused.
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
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Could not notify chat that icebath is paused")
	}
	return true
}

// writer formats the message author and platform title for pause and audit notices.
func writer(link *Link, from Person) string {
	return cmp.Or(from.Name, strs.First(from.Aliases), from.ID, "someone") + " on " + link.Platform.Title
}
