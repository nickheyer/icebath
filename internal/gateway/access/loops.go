package access

import (
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
)

// One chat of an app of a profile
type chatKey struct {
	profile, app, chat string
}

// Messages of bots a chat brought within the window, oldest first, and until when the chat is left alone
type loop struct {
	events []time.Time
	until  time.Time
}

// Counts one message of a bot that was let in, false when the chat is left alone: bots that bring more messages within the window than
// the profile lets them keep answering each other, so every message of a bot in that chat is dropped until the pause is over
func (a *Access) loopAdmits(cfg *config.Config, app, chat string) bool {
	if held := cfg.Get(accessconfig.BotLoopGuard); held != nil && !on(held) {
		return true
	}
	most := cfg.GetInt(accessconfig.BotLoopEvents)
	if most <= 0 {
		most = accessconfig.DefaultLoopEvents
	}
	window, cooldown := cfg.GetDuration(accessconfig.BotLoopWindow), cfg.GetDuration(accessconfig.BotLoopCooldown)
	if window <= 0 {
		window = accessconfig.DefaultLoopWindow
	}
	if cooldown <= 0 {
		cooldown = accessconfig.DefaultLoopCooldown
	}
	key, now := chatKey{cfg.Profile(), app, chat}, a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweep(now, window)
	l := a.loops[key]
	if l == nil {
		l = &loop{}
		a.loops[key] = l
	}
	if now.Before(l.until) {
		return false
	}
	for len(l.events) > 0 && now.Sub(l.events[0]) >= window {
		l.events = l.events[1:]
	}
	if len(l.events) >= most {
		l.events, l.until = nil, now.Add(cooldown)
		log.Warn().Str("profile", key.profile).Str("app", app).Str("chat", chat).Dur("pause", cooldown).
			Msg("Bots keep answering each other in a chat, so their messages there are dropped for a while")
		return false
	}
	l.events = append(l.events, now)
	return true
}

// sweep releases chats without a bot message for a window and past their pause, at most once per window. It is called under the engine's
// lock.
func (a *Access) sweep(now time.Time, window time.Duration) {
	if now.Sub(a.swept) < window {
		return
	}
	a.swept = now
	for key, l := range a.loops {
		if !now.Before(l.until) && (len(l.events) == 0 || now.Sub(l.events[len(l.events)-1]) >= window) {
			delete(a.loops, key)
		}
	}
}
