package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Fewest messages of a session worth shortening
	tidyLeast = 4
	// Share of the window of its model a session must fill before its chat is shortened ahead of a reply
	tidyShare = 0.85
	// Longest wait after a failed cleanup, whatever the failures in a row make of the wait of the settings
	tidyLongest = time.Hour
	// Wait after a cleanup that left the chat as long as it was, which counts as no failure
	tidyRetry = time.Minute
	// Share of its tokens a cleanup must free to count as having shortened a chat it dropped no message of
	tidyGain = 0.05
)

// How many times the wait of the settings a chat waits after a failed cleanup, by failures in a row
var tidyLadder = []int{1, 3, 9}

// What a chat is told of its cleanup: that the reply starts while it still runs, that it was given up for taking too long, and that it
// failed, then what the person can do about it, and what to do where it keeps failing
const (
	tidyRunning = "The older messages of this chat are still being summarized, so this reply starts without the summary."
	tidyLate    = "⚠ Shortening this chat took too long, so nothing was changed and every message is kept."
	tidyFailed  = "⚠ Shortening this chat failed, so nothing was changed and every message is kept."
	tidyDo      = " Send /compress to try again, or /new to start over."
	tidyAgain   = " If it keeps happening, send /doctor."
)

// What shortens a chat grown too long before a reply, as the host sees it. The registrant that answers in chats says so by having this
// too: how long a session is, and a summary of its older messages made beside whatever else the session does
type Tidier interface {
	// How long the session is now
	Length(ctx context.Context, session string) (Length, error)
	// Summarizes the older messages of the session in their place, beside whatever else the session does, within the limits, and sends
	// what came of it once it ended. No channel where it could not begin, as when the agent is closing
	Tidy(ctx context.Context, session string, limits Limits) (<-chan Tidied, error)
}

// How long a session is, as the cleanup of a long chat weighs it
type Length struct {
	// Messages of the session the model is sent
	Messages int
	// Tokens they take, and the most the model of the session takes in at once; zero where not known
	Tokens, Window int
	// The session works now: a reply runs in it, or something waits to
	Busy bool
	// Long sessions are shortened for it: the profile has that turned on, and the messages are icebath's to keep rather than the
	// provider's own
	Shortens bool
}

// Limits of one cleanup: the longest the summary model may stay silent, the longest the whole may take, and the tokens the session took
// as it began
type Limits struct {
	Idle, Ceiling time.Duration
	Tokens        int
}

// What came of the cleanup of a session
type Tidied struct {
	// The summary took the place of the older messages
	Stored bool
	// Messages of the session the model is sent and the tokens they take, before the cleanup, and after it
	Messages, Tokens int
	Left, Remaining  int
	// Why the summary failed, every message kept as it was; empty when it did not
	Failure string
	// It was given up: the summary model stayed silent for the limit, or the whole took longer than its limit
	Stalled, Overran bool
	// Icebath stopped before it ended, which is no failure of the summary
	Cut bool
}

// Whether a session is long enough to shorten before a reply: it holds the limit of messages, or what it takes fills the share of the
// window of its model. A session of fewer than four messages never is
func long(length Length, limit int) bool {
	if length.Messages < tidyLeast {
		return false
	}
	if limit > 0 && length.Messages >= limit {
		return true
	}
	return length.Window > 0 && float64(length.Tokens) >= float64(length.Window)*tidyShare
}

// How long a chat waits after a failed cleanup: the wait of the settings, three times that after two failures in a row and nine times
// after three or more, an hour at most
func rest(base time.Duration, streak int) time.Duration {
	if base <= 0 {
		return 0
	}
	times := tidyLadder[min(max(streak, 1), len(tidyLadder))-1]
	return min(base*time.Duration(times), tidyLongest)
}

// Whether the cleanup shortened the chat: it was stored, and dropped messages or freed more than a twentieth of the tokens
func eased(tidied Tidied) bool {
	if !tidied.Stored {
		return false
	}
	return tidied.Left < tidied.Messages || float64(tidied.Remaining) < float64(tidied.Tokens)*(1-tidyGain)
}

// What follows a cleanup that ended
type tidyEnd int

const (
	// Nothing: it was cut short by a stop of icebath, or stored without making the chat any shorter
	tidyNothing tidyEnd = iota
	// It shortened the chat, so the failures counted for the chat are forgotten
	tidyEased
	// It failed, so one more failure is counted and the next cleanup waits by the ladder
	tidyFailure
	// It left the chat as it was for no fault of the summary, so the next cleanup waits a short while and no failure is counted
	tidyFruitless
)

// What follows the cleanup as it ended, the failure kept with the session for it, and what the chat is told; within gives the limit of
// the whole, which a cleanup that overran names
func judged(tidied Tidied, within time.Duration) (tidyEnd, string, string) {
	switch {
	case tidied.Cut:
		return tidyNothing, "", ""
	case tidied.Stored && eased(tidied):
		return tidyEased, "", ""
	case tidied.Stored:
		return tidyNothing, "", ""
	case tidied.Stalled:
		return tidyFailure, sessions.CleanupStalled, tidyLate + tidyDo + tidyAgain
	case tidied.Overran:
		return tidyFailure, "The cleanup of this chat before a reply took longer than " + strs.About(within) + ".", tidyLate + tidyDo
	case tidied.Failure != "":
		why := strs.Full(tidied.Failure)
		return tidyFailure, "The cleanup of this chat before a reply failed. " + why, tidyFailed + " " + why + tidyDo + tidyAgain
	}
	return tidyFruitless, sessions.CleanupFruitless, ""
}

// The messages a reply is sent of a session that holds more than the most: what the session was told at its start, then the newest
// ones, as many as make up the most with those, from the first of them that is no result of a tool, whose call would be left behind.
// The same messages where they are no more than the most, or the most is zero
func Newest(messages []*sessionsv1.Message, most int) []*sessionsv1.Message {
	if most <= 0 || len(messages) <= most {
		return messages
	}
	head := 0
	for head < len(messages) && messages[head].GetRole() == sessionsv1.Role_ROLE_SYSTEM {
		head++
	}
	head = min(head, most-1)
	start := len(messages) - (most - head)
	for start < len(messages) && messages[start].GetRole() == sessionsv1.Role_ROLE_TOOL {
		start++
	}
	return append(slices.Clone(messages[:head]), messages[start:]...)
}

// Most messages a reply of a session of the app is sent, the newest ones, as the cleanup of long chats bounds a chat it could not
// shorten; no bound, zero, for what is no chat app of the profile of the settings
func (r *Registry) Most(cfg *config.Config, app string) int {
	if _, ok := r.Platform(cfg, app); !ok {
		return 0
	}
	return cfg.GetInt(gatewayconfig.CleanupLimit)
}

// The limits of a cleanup as the profile of the settings has them: the whole is given at least as long as the summary model may stay
// silent
func tidyLimits(cfg *config.Config, tokens int) Limits {
	idle := cfg.GetDuration(gatewayconfig.CleanupIdle)
	return Limits{Idle: idle, Ceiling: max(cfg.GetDuration(gatewayconfig.CleanupCeiling), idle), Tokens: tokens}
}

// Shortens the session of the chat before the agent answers a message there, where the session grew too long: it holds the limit of
// messages of the profile, or nearly fills the window of its model. The message waits for the summary no longer than the profile lets
// it, after which the reply starts on the chat as it stands, the chat is told so, and the summary takes its place once it is done. No
// cleanup begins while the session works, while another summary of it runs, or while a summary that failed lately still holds it off
func (g *Gateway) shorten(ctx context.Context, link *Link, r *route, agent Agent, session string) {
	tidier, ok := agent.(Tidier)
	if !ok {
		return
	}
	cfg := link.Config
	length, err := tidier.Length(ctx, session)
	if err != nil {
		link.Log().Debug().Str("session", session).Err(err).Msg("How long the session of a chat is could not be told")
		return
	}
	if !length.Shortens || length.Busy || !long(length, cfg.GetInt(gatewayconfig.CleanupLimit)) {
		return
	}
	store, err := g.store(cfg)
	if err != nil {
		return
	}
	if held, err := store.CompressionCooldown(ctx, session); err != nil || time.Until(held.Until) > 0 {
		link.Log().Info().Str("session", session).Err(err).Dur("left", max(time.Until(held.Until), 0)).
			Msg("A long chat is not shortened before this reply, a summary of it having failed lately")
		return
	}
	// A summary of the session that may run already, which a failed look counts as, is not joined by another
	if holder, err := store.CompressionHolder(ctx, session); err != nil || holder != "" {
		link.Log().Info().Str("session", session).Err(err).Msg("A long chat is not shortened before this reply, a summary of it running already")
		return
	}
	limits := tidyLimits(cfg, length.Tokens)
	link.Log().Info().Str("session", session).Int("messages", length.Messages).Int("tokens", length.Tokens).Int("window", length.Window).
		Msg("A long chat is shortened before the reply")
	// The summary outlives the message it began for, and ends with icebath
	done, err := tidier.Tidy(context.WithoutCancel(ctx), session, limits)
	if err != nil || done == nil {
		if err != nil {
			link.Log().Warn().Str("session", session).Err(err).Msg("The cleanup of a long chat could not begin")
		}
		return
	}
	hold := time.NewTimer(cfg.GetDuration(gatewayconfig.CleanupHold))
	defer hold.Stop()
	select {
	case tidied := <-done:
		g.shortened(ctx, link, r, session, tidied, limits)
	case <-hold.C:
		link.Log().Info().Str("session", session).Msg("The cleanup of a long chat goes on while the reply starts without it")
		g.warned(ctx, link, r, tidyRunning, true)
		g.background(func() {
			select {
			case tidied := <-done:
				g.shortened(context.WithoutCancel(ctx), link, r, session, tidied, limits)
			case <-g.ctx.Done():
			}
		})
	case <-ctx.Done():
	}
}

// Takes what came of a cleanup: one that shortened the chat forgets the failures counted for it, one that failed counts one more and
// has the next wait by them, one that left the chat as it was has the next wait a short while, and the chat is told of a failure
func (g *Gateway) shortened(ctx context.Context, link *Link, r *route, session string, tidied Tidied, limits Limits) {
	end, why, told := judged(tidied, limits.Ceiling)
	log := link.Log().With().Str("session", session).Int("messages", tidied.Messages).Int("left", tidied.Left).Int("tokens", tidied.Tokens).
		Int("remaining", tidied.Remaining).Logger()
	store, err := g.store(link.Config)
	if err != nil {
		log.Warn().Err(err).Msg("What came of the cleanup of a long chat could not be kept")
		return
	}
	switch end {
	case tidyNothing:
		log.Info().Bool("stored", tidied.Stored).Bool("cut", tidied.Cut).Msg("The cleanup of a long chat ended without making it shorter")
	case tidyEased:
		log.Info().Msg("The cleanup of a long chat shortened it")
		if _, err := store.HygieneFailures(context.WithoutCancel(ctx), r.Key, false); err != nil {
			log.Warn().Err(err).Msg("The failed cleanups of a chat could not be forgotten")
		}
	case tidyFailure:
		streak, err := store.HygieneFailures(context.WithoutCancel(ctx), r.Key, true)
		if err != nil {
			log.Warn().Err(err).Msg("A failed cleanup of a chat could not be counted")
			streak = 1
		}
		wait := rest(link.Config.GetDuration(gatewayconfig.CleanupCooldown), streak)
		log.Warn().Int("failures", streak).Dur("wait", wait).Str("why", why).Msg("The cleanup of a long chat failed")
		g.heldOff(ctx, link, store, session, wait, why)
	case tidyFruitless:
		log.Info().Dur("wait", tidyRetry).Msg("The cleanup of a long chat left it as long as it was")
		g.heldOff(ctx, link, store, session, tidyRetry, why)
	}
	if told != "" {
		g.warned(ctx, link, r, told, false)
	}
}

// Holds the next cleanup of the session off for the wait, kept with the session beside what its summaries keep there, why with it. A
// longer wait kept there already stands, such as one a summary of a reply set meanwhile
func (g *Gateway) heldOff(ctx context.Context, link *Link, store sessions.Store, session string, wait time.Duration, why string) {
	if wait <= 0 {
		return
	}
	ctx = context.WithoutCancel(ctx)
	held, err := store.CompressionCooldown(ctx, session)
	if err == nil {
		until := time.Now().Add(wait)
		if held.Until.After(until) {
			return
		}
		held.Until, held.Error = until, why
		err = store.SetCompressionCooldown(ctx, session, held)
	}
	if err != nil {
		link.Log().Warn().Str("session", session).Err(err).Msg("The wait after a failed cleanup of a chat could not be kept")
	}
}

// Tells the chat a warning of its cleanup, unless the profile keeps warnings out of the chats of the app. A short one, as fades says, is
// taken back once Notice lifetime passed
func (g *Gateway) warned(ctx context.Context, link *Link, r *route, text string, fades bool) {
	if link.shows(gatewayconfig.LeafQuietWarnings, false) {
		return
	}
	if fades {
		g.brief(ctx, link, r, text)
		return
	}
	g.tell(ctx, link, r, text)
}

// A chat whose cleanup before a reply failed
type Untidied struct {
	// What a person calls the app, and the chat: its title, else who it is with, else its id
	App, Chat string
	// Cleanups that failed in a row
	Failures int
	// Why the last one failed and when the next is tried, as kept with the session of the chat; empty and zero once the wait is over
	Why   string
	Until time.Time
}

// The chats of the profile of the settings whose cleanups before a reply failed, by app and chat, read from the sessions of the profile,
// so any icebath of the computer tells them
func (g *Gateway) Untidied(ctx context.Context, cfg *config.Config) ([]Untidied, error) {
	store, err := g.store(cfg)
	if err != nil {
		return nil, err
	}
	streaks, err := store.HygieneStreaks(ctx, sessions.ChatNamespace(cfg.Profile()))
	if err != nil || len(streaks) == 0 {
		return nil, err
	}
	var out []Untidied
	for _, platform := range g.Platforms(cfg) {
		entries, err := store.Routes(ctx, platform.Name)
		if err != nil {
			return nil, err
		}
		for key, entry := range entries {
			streak, failed := streaks[key]
			if !failed {
				continue
			}
			kept := &route{}
			if json.Unmarshal([]byte(entry), kept) != nil {
				continue
			}
			chat := Untidied{App: platform.Title, Chat: cmp.Or(kept.Chat.Title, kept.User.Name, kept.Chat.ID), Failures: streak}
			if held, err := store.CompressionCooldown(ctx, kept.Session); err == nil && time.Until(held.Until) > 0 {
				chat.Why, chat.Until = held.Error, held.Until
			}
			out = append(out, chat)
		}
	}
	slices.SortFunc(out, func(a, b Untidied) int { return cmp.Or(cmp.Compare(a.App, b.App), cmp.Compare(a.Chat, b.Chat)) })
	return out, nil
}
