package gateway

import (
	"context"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Serves records that this process is the server of its settings folder. The kernel says so before any other step of the start, so
// the stop of a server whose start fails early, before it registers or reaches its chat apps, still counts as a stop of the host the
// notice loop chain follows (hosting).
func (g *Gateway) Serves() {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	g.lifecycle.server = true
}

// hosting reports whether this process hosts the chat apps of its settings folder, so its stop tells chats and counts in the notice
// loop chain: it is the server (Serves), whether or not it got as far as connecting its chat apps, or its chat apps service started, as
// it does in a window whose runner starts. A sessions-only server runs the chat apps service with no profile to connect.
func (g *Gateway) hosting() bool {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	return g.lifecycle.server || g.lifecycle.served
}

// homeChat is the home chat of one scheduled profile's chat app, with the connected link that reaches it.
type homeChat struct {
	link *Link
	chat Chat
	key  string
}

// homeChats returns the home chat of every chat app connected for a profile this process serves, each reached through that profile's
// own bot.
func (g *Gateway) homeChats() []homeChat {
	if g.runner == nil {
		return nil
	}
	var homes []homeChat
	for _, profile := range g.runner.Scheduled() {
		cfg := g.settings(profile)
		for _, platform := range g.Platforms(cfg) {
			if strings.TrimSpace(cfg.GetString(gatewayconfig.Home(platform.Name))) == "" || !g.wanted(cfg, platform) {
				continue
			}
			chat, err := g.address(cfg, platform, "")
			if err != nil {
				continue
			}
			link, ok := g.linked(profile, platform.Name)
			if !ok {
				continue
			}
			if _, err := link.connection(); err != nil {
				continue
			}
			homes = append(homes, homeChat{link: link, chat: chat, key: homeKey(profile, platform.Name, chat)})
		}
	}
	return homes
}

// homesHalting tells the home chat of every connected chat app of the profiles this process serves that icebath is stopping, or
// restarting, with notice, then settles what the next boot owes those chats. delivered holds the chats (homeKey) the notice to chats
// with work in progress already reached; a home chat among them is not told twice and is owed the online notice like one told here.
// The broadcast stays quiet when a chat asked for this restart, which hears about it itself, and when stops repeat in a loop. Each home
// chat app whose restart notices are off, or that hides warning notices, is skipped.
func (g *Gateway) homesHalting(ctx context.Context, notice string, delivered map[string]bool) {
	homes := g.homeChats()
	var mu sync.Mutex
	reached := map[string]bool{}
	for _, home := range homes {
		if delivered[home.key] {
			reached[home.link.Profile()] = true
		}
	}
	g.lifecycle.mu.Lock()
	asked := len(g.lifecycle.asking) > 0
	g.lifecycle.mu.Unlock()
	checked, muted := false, false
	switch {
	case asked:
		log.Info().Msg("Home chats are not told about the stop because a chat asked for this restart and is told itself")
	default:
		checked = true
		muted = g.noticeLooping()
	}
	if !asked && !muted {
		var posting sync.WaitGroup
		for _, home := range homes {
			if delivered[home.key] || g.hushed(home.link, home.chat) {
				continue
			}
			posting.Go(func() {
				defer g.spared(home.link, "telling a home chat that icebath is stopping")
				if _, _, err := g.posts(ctx, home.link, home.chat, notice, sending{role: Interim}); err != nil {
					home.link.Log().Debug().Str("chat", home.chat.ID).Err(err).Msg("Could not tell the home chat that icebath is stopping")
					return
				}
				mu.Lock()
				reached[home.link.Profile()] = true
				mu.Unlock()
			})
		}
		posting.Wait()
	}
	g.homeDebt(reached, checked, muted)
}

// homeDebt makes the next boot's online notice match this stop's notice. A home chat told icebath is stopping is owed the matching
// online notice whatever stopped it, a service manager restart or a plain stop included, while a stop the loop guard quieted owes
// nothing, so the loop stays quiet at both ends. A notice that reached a home chat spends a slot of the loop chain.
func (g *Gateway) homeDebt(reached map[string]bool, checked, muted bool) {
	g.lifecycle.mu.Lock()
	g.lifecycle.muted = muted
	if len(reached) > 0 {
		if g.lifecycle.owed == nil {
			g.lifecycle.owed = map[string]bool{}
		}
		for profile := range reached {
			g.lifecycle.owed[profile] = true
		}
	}
	g.lifecycle.mu.Unlock()
	if len(reached) > 0 && checked {
		g.noticeDelivered()
	}
}

// onlineOwed reports whether the next boot owes the home chats of profile the online notice: they were told at this stop that icebath
// is stopping. The online marker is written for such a profile even when the stop is not a planned restart (startup.go).
func (g *Gateway) onlineOwed(profile string) bool {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	return g.lifecycle.owed[profile]
}

// onlineMuted reports whether the restart loop guard quieted this stop's home notice, in which case the next boot owes no online notice
// and the online marker is not written.
func (g *Gateway) onlineMuted() bool {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	return g.lifecycle.muted
}
