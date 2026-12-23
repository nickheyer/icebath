package access

import (
	"crypto/sha256"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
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

// ask identifies one bot message by its sender and the digest of its words, so a bot repeating a message in an exchange is one hop.
type ask struct {
	sender string
	digest [sha256.Size]byte
}

// chain is one exchange between bots in a chat since a person last wrote there.
type chain struct {
	// hops counts the bot messages the exchange admitted, and asks holds the sender and words of each.
	hops int
	asks map[ask]bool
	// replied is the bot this bot's last delivered reply in the chat answered.
	replied string
	// held stops bot messages from starting replies after a reply failed on the account. until is when the hold lifts by itself, zero
	// for a hold that lasts until a person writes or a reply succeeds
	held  bool
	until time.Time
	// failed is when a reply in the chat last failed or was stopped, and updated is when the exchange last changed.
	failed, updated time.Time
}

// holding reports whether the chain still holds bot messages at now.
func (c *chain) holding(now time.Time) bool {
	return c.held && (c.until.IsZero() || now.Before(c.until))
}

// guard is the bot loop protection of a profile: the message budget per window and its cooldown, and the exchange rules.
type guard struct {
	on               bool
	most, hops       int
	window, cooldown time.Duration
	replies          bool
}

// guarding resolves the bot loop protection settings of cfg's profile, keeping the default for a value that is not positive.
func guarding(cfg *config.Config) guard {
	g := guard{on: true, most: cfg.GetInt(accessconfig.BotLoopEvents), hops: cfg.GetInt(accessconfig.BotLoopHops),
		window: cfg.GetDuration(accessconfig.BotLoopWindow), cooldown: cfg.GetDuration(accessconfig.BotLoopCooldown),
		replies: cfg.GetBool(accessconfig.BotReplies)}
	if held := cfg.Get(accessconfig.BotLoopGuard); held != nil && !on(held) {
		g.on = false
	}
	if g.most <= 0 {
		g.most = accessconfig.DefaultLoopEvents
	}
	if g.hops <= 0 {
		g.hops = accessconfig.DefaultLoopHops
	}
	if g.window <= 0 {
		g.window = accessconfig.DefaultLoopWindow
	}
	if g.cooldown <= 0 {
		g.cooldown = accessconfig.DefaultLoopCooldown
	}
	return g
}

// loopAdmits records an accepted bot message in a chat and returns false if the chat is in cooldown.
// When bot messages within the window exceed the profile limit, all bot messages in that chat are dropped until cooldown ends.
func (a *Access) loopAdmits(cfg *config.Config, app, chat string) bool {
	g := guarding(cfg)
	if !g.on {
		return true
	}
	key, now := chatKey{cfg.Profile(), app, chat}, a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweep(now, g)
	l := a.loops[key]
	if l == nil {
		l = &loop{}
		a.loops[key] = l
	}
	if now.Before(l.until) {
		return false
	}
	for len(l.events) > 0 && now.Sub(l.events[0]) >= g.window {
		l.events = l.events[1:]
	}
	if len(l.events) >= g.most {
		l.events, l.until = nil, now.Add(g.cooldown)
		log.Warn().Str("profile", key.profile).Str("app", app).Str("chat", chat).Dur("pause", g.cooldown).
			Msg("Bot loop detected in chat; dropping bot messages temporarily")
		return false
	}
	l.events = append(l.events, now)
	return true
}

// Chain applies the bot exchange rules to a message admitted in a chat of the receiving profile cfg, once per message. A message from
// a person ends the exchange in the chat. A bot message is refused while a reply that failed on the account holds the chat, when the
// bot repeats a message it sent in the exchange, when it answers the reply this bot delivered to it unless Answer bot replies is on,
// and once the exchange holds the Bot exchange limit of messages. An exchange idle for the loop cooldown starts over. Why says what
// refused a message.
func (a *Access) Chain(cfg *config.Config, app, chat, sender, text string, bot bool) (ok bool, why string) {
	g := guarding(cfg)
	if !g.on {
		return true, ""
	}
	key, now := chatKey{cfg.Profile(), normal(app), chat}, a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweep(now, g)
	if !bot {
		delete(a.chains, key)
		return true, ""
	}
	c := a.chains[key]
	if c != nil && c.held {
		if c.holding(now) {
			return false, "a reply that failed on the account holds bot messages in this chat"
		}
		// The limit lifted, so this message starts a fresh exchange.
		c = nil
	}
	if c == nil || now.Sub(c.updated) > g.cooldown {
		c = &chain{asks: map[ask]bool{}}
		a.chains[key] = c
	}
	c.updated = now
	asked := ask{sender: sender, digest: sha256.Sum256([]byte(strings.Join(strings.Fields(text), " ")))}
	switch {
	case c.asks[asked]:
		return false, "the bot repeated a message of this exchange"
	case !g.replies && c.replied != "" && c.replied == sender:
		return false, "the bot answered the reply this bot gave it"
	case c.hops >= g.hops:
		return false, "the bot exchange reached its message limit"
	}
	c.hops++
	c.asks[asked] = true
	return true, ""
}

// Replied records that this bot's reply to the bot recipient was delivered in the chat, so the recipient's next message there answers
// an answer. A reply still waiting for its turn, or a message the reply chose to leave unanswered, records nothing.
func (a *Access) Replied(cfg *config.Config, app, chat, recipient string) {
	if recipient == "" || !guarding(cfg).on {
		return
	}
	key, now := chatKey{cfg.Profile(), normal(app), chat}, a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.chains[key]
	if c == nil {
		c = &chain{asks: map[ask]bool{}}
		a.chains[key] = c
	}
	c.replied, c.updated = recipient, now
}

// Failed records that a reply in the chat failed or was stopped. A failure on the account (billing or credentials) that no retry fixes
// holds the chat: bot messages start no reply there until a person writes or a reply succeeds, or until resets when the provider said
// when its limit lifts. A reset time already past holds nothing.
func (a *Access) Failed(cfg *config.Config, app, chat string, account bool, resets time.Time) {
	g := guarding(cfg)
	if !g.on {
		return
	}
	key, now := chatKey{cfg.Profile(), normal(app), chat}, a.now()
	if account && !resets.IsZero() && !now.Before(resets) {
		account = false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.chains[key]
	if c == nil {
		if !account {
			return
		}
		c = &chain{asks: map[ask]bool{}}
		a.chains[key] = c
	}
	c.failed, c.updated = now, now
	if !account {
		return
	}
	c.held, c.until = true, resets
	if resets.IsZero() {
		log.Info().Str("profile", key.profile).Str("app", key.app).Str("chat", chat).
			Msg("A reply failed on the account; bot messages start no reply in this chat until a person writes")
		return
	}
	log.Info().Str("profile", key.profile).Str("app", key.app).Str("chat", chat).Time("until", resets).
		Msg("A reply failed on the account; bot messages start no reply in this chat until its limit lifts")
}

// Ended records that a reply in the chat that began at began finished. A reply that neither failed nor was stopped since it began
// proves the account works again, so it lifts a hold.
func (a *Access) Ended(cfg *config.Config, app, chat string, began time.Time) {
	if began.IsZero() || !guarding(cfg).on {
		return
	}
	key := chatKey{cfg.Profile(), normal(app), chat}
	a.mu.Lock()
	defer a.mu.Unlock()
	if c := a.chains[key]; c != nil && c.held && c.failed.Before(began) {
		delete(a.chains, key)
	}
}

// sweep evicts chats with no bot messages for a full window and an expired cooldown, and exchanges idle for the cooldown that hold
// nothing, at most once per window. Callers must hold the engine lock.
func (a *Access) sweep(now time.Time, g guard) {
	if now.Sub(a.swept) < g.window {
		return
	}
	a.swept = now
	for key, l := range a.loops {
		if !now.Before(l.until) && (len(l.events) == 0 || now.Sub(l.events[len(l.events)-1]) >= g.window) {
			delete(a.loops, key)
		}
	}
	for key, c := range a.chains {
		if !c.holding(now) && now.Sub(c.updated) > g.cooldown {
			delete(a.chains, key)
		}
	}
}
