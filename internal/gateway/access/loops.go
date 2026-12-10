package access

import (
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
)

// chatKey identifies a chat on a chat app within a profile.
type chatKey struct {
	profile, app, chat string
}

// loop tracks recent bot message timestamps and an active cooldown deadline for a chat.
type loop struct {
	events []time.Time
	until  time.Time
}

// loopAdmits records an accepted bot message in a chat and returns false if the chat is in cooldown.
// When bot messages within the window exceed the profile limit, all bot messages in that chat are dropped until cooldown ends.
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
			Msg("Bot loop detected in chat; dropping bot messages temporarily")
		return false
	}
	l.events = append(l.events, now)
	return true
}

// sweep evicts chats with no bot messages for a full window and an expired cooldown, at most once per window.
// Callers must hold the engine lock.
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
