package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Minimum messages required before pre-reply compaction runs.
	tidyLeast = 4
	// Context window fraction that triggers pre-reply compaction.
	tidyShare = 0.85
	// Maximum cooldown after consecutive compaction failures.
	tidyLongest = time.Hour
	// Cooldown after a compaction that yielded no net reduction.
	tidyRetry = time.Minute
	// Minimum token reduction fraction required when message count is unchanged.
	tidyGain = 0.05
)

// Cooldown multipliers indexed by consecutive failure count.
var tidyLadder = []int{1, 3, 9}

// User-facing notices for pre-reply chat compaction.
const (
	tidyRunning = "Older messages are still being summarized, so this reply is starting without the summary."
	tidyLate    = "⚠ Compacting this chat timed out: all messages remain unchanged."
	tidyFailed  = "⚠ Compacting this chat failed: all messages remain unchanged."
	tidyDo      = " Run /compress to retry, or /new to start a new session."
	// tidyHelper tells a chat that its summary model failed and the summary was made another way.
	tidyHelper = "ℹ️ The model set for summaries (%s) failed%s, so this chat was summarized another way. Nothing was lost. " +
		"Check the summary model in /settings."
	tidyAgain = " If this persists, run /doctor."
)

// Tidier provides session length metrics and background compaction before a reply.
type Tidier interface {
	// Length returns the current size and compaction eligibility of session.
	Length(ctx context.Context, session string) (Length, error)
	// Tidy summarizes older messages in session within limits and sends the result when done,
	// or returns a nil channel if compaction cannot start.
	Tidy(ctx context.Context, session string, limits Limits) (<-chan Tidied, error)
}

// Length describes a session's size and compaction eligibility.
type Length struct {
	// Number of model-visible messages in the session.
	Messages int
	// Current token count and model context window size (zero if unknown).
	Tokens, Window int
	// True if a turn or queued work is currently running in the session.
	Busy bool
	// True if auto-compaction is enabled and messages are managed locally by icebath.
	Shortens bool
}

// Limits configures timeouts and initial token budget for a single compaction run.
type Limits struct {
	Idle, Ceiling time.Duration
	Tokens        int
	// Window is the model's context window the session was measured against, zero when unknown.
	Window int
}

// tidyCrowded is the share of the context window a session may still fill after a summary before the log says it stays near the limit.
const tidyCrowded = 0.95

// Tidied reports the outcome of a session compaction run.
type Tidied struct {
	// True if the summary replaced older messages.
	Stored bool
	// Message and token counts before and after compaction.
	Messages, Tokens int
	Left, Remaining  int
	// Failure reason if compaction failed (empty on success).
	Failure string
	// True if compaction timed out on idle wait or overall ceiling.
	Stalled, Overran bool
	// True if compaction was interrupted by icebath shutdown (not a summary failure).
	Cut bool
	// Helper names the configured summary model that failed when the summary was then made another way, with HelperWhy saying how it
	// failed. The chat is told, since only its owner can fix that setting.
	Helper, HelperWhy string
}

// long reports whether a session meets the message count or context window threshold for compaction.
func long(length Length, limit int) bool {
	if length.Messages < tidyLeast {
		return false
	}
	if limit > 0 && length.Messages >= limit {
		return true
	}
	return length.Window > 0 && float64(length.Tokens) >= float64(length.Window)*tidyShare
}

// rest returns the failure cooldown duration scaled by consecutive failure streak, capped at tidyLongest.
func rest(base time.Duration, streak int) time.Duration {
	if base <= 0 {
		return 0
	}
	times := tidyLadder[min(max(streak, 1), len(tidyLadder))-1]
	return min(base*time.Duration(times), tidyLongest)
}

// eased reports whether compaction dropped messages or freed more than tidyGain of tokens.
func eased(tidied Tidied) bool {
	if !tidied.Stored {
		return false
	}
	return tidied.Left < tidied.Messages || float64(tidied.Remaining) < float64(tidied.Tokens)*(1-tidyGain)
}

// tidyEnd classifies how a completed compaction affects failure streaks and cooldowns.
type tidyEnd int

const (
	// Cut by shutdown or stored without net reduction.
	tidyNothing tidyEnd = iota
	// Reduced chat size: reset failure streak.
	tidyEased
	// Failed: increment failure streak and apply backoff cooldown.
	tidyFailure
	// Produced no reduction without error: apply short retry cooldown without incrementing streak.
	tidyFruitless
)

// judged classifies a compaction result into an outcome, stored cooldown reason, and user notice.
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
		return tidyFailure, "Summarizing this chat before a reply took longer than " + strs.About(within) + ".", tidyLate + tidyDo
	case tidied.Failure != "":
		why := strs.Full(tidied.Failure)
		return tidyFailure, "Summarizing this chat before a reply failed. " + why, tidyFailed + " " + why + tidyDo + tidyAgain
	}
	return tidyFruitless, sessions.CleanupFruitless, ""
}

// Newest retains leading system messages and up to most total messages, trimming leading orphaned tool results.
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

// Most returns the configured message limit for app, or 0 if app is unregistered.
func (r *Registry) Most(cfg *config.Config, app string) int {
	if _, ok := r.Platform(cfg, app); !ok {
		return 0
	}
	return cfg.GetInt(gatewayconfig.CleanupLimit)
}

// tidyLimits builds compaction Limits from cfg, ensuring Ceiling is at least Idle.
func tidyLimits(cfg *config.Config, tokens int) Limits {
	idle := cfg.GetDuration(gatewayconfig.CleanupIdle)
	return Limits{Idle: idle, Ceiling: max(cfg.GetDuration(gatewayconfig.CleanupCeiling), idle), Tokens: tokens}
}

// shorten compacts an oversized session before running an agent turn, waiting up to CleanupHold before proceeding.
func (g *Gateway) shorten(ctx context.Context, link *Link, r *route, agent Agent, session string) {
	tidier, ok := agent.(Tidier)
	if !ok {
		return
	}
	cfg := link.Config
	length, err := tidier.Length(ctx, session)
	if err != nil {
		link.Log().Debug().Str("session", session).Err(err).Msg("Failed to measure chat session length")
		return
	}
	if !length.Shortens || length.Busy || !long(length, cfg.GetInt(gatewayconfig.CleanupLimit)) {
		return
	}
	store, err := g.store(cfg)
	if err != nil {
		return
	}
	// Ignore cooldown read errors so transient store issues do not block compaction.
	until, _, err := store.ActiveCooldown(ctx, session, time.Now())
	if err != nil {
		link.Log().Debug().Str("session", session).Err(err).Msg("Failed to read compaction cooldown")
	}
	if !until.IsZero() {
		link.Log().Info().Str("session", session).Dur("left", max(time.Until(until), 0)).
			Msg("Skipping pre-reply compaction due to active failure cooldown")
		return
	}
	limits := tidyLimits(cfg, length.Tokens)
	limits.Window = length.Window
	link.Log().Info().Str("session", session).Int("messages", length.Messages).Int("tokens", length.Tokens).Int("window", length.Window).
		Msg("Starting pre-reply chat compaction")
	// Detach cancellation so compaction completes in the background if the turn proceeds.
	done, err := tidier.Tidy(context.WithoutCancel(ctx), session, limits)
	if err != nil || done == nil {
		if err != nil {
			link.Log().Warn().Str("session", session).Err(err).Msg("Failed to start pre-reply compaction")
		}
		return
	}
	hold := time.NewTimer(cfg.GetDuration(gatewayconfig.CleanupHold))
	defer hold.Stop()
	select {
	case tidied := <-done:
		g.shortened(ctx, link, r, session, tidied, limits)
	case <-hold.C:
		link.Log().Info().Str("session", session).Msg("Pre-reply compaction continuing in background")
		g.warned(ctx, link, r, tidyRunning, true)
		g.background(func() {
			select {
			case tidied := <-done:
				g.shortened(context.WithoutCancel(ctx), link, r, session, tidied, limits)
			case <-g.ctx.Done():
			}
		})
	case <-ctx.Done():
		// The chat app went away while the summary ran. The summary goes on, and what became of it is still recorded, so a
		// failure spaces the next try instead of holding the next message behind the same failure.
		g.background(func() {
			select {
			case tidied := <-done:
				g.shortened(context.WithoutCancel(ctx), link, r, session, tidied, limits)
			case <-g.ctx.Done():
			}
		})
	}
}

// shortened records compaction outcome metrics, failure streaks, cooldowns, and user warnings.
func (g *Gateway) shortened(ctx context.Context, link *Link, r *route, session string, tidied Tidied, limits Limits) {
	end, why, told := judged(tidied, limits.Ceiling)
	log := link.Log().With().Str("session", session).Int("messages", tidied.Messages).Int("left", tidied.Left).Int("tokens", tidied.Tokens).
		Int("remaining", tidied.Remaining).Logger()
	store, err := g.store(link.Config)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to record compaction result")
		return
	}
	// Track streaks under the destination profile key if the session moved during compaction.
	r.mu.Lock()
	key := r.hygieneKey()
	r.mu.Unlock()
	switch end {
	case tidyNothing:
		log.Info().Bool("stored", tidied.Stored).Bool("cut", tidied.Cut).Msg("Pre-reply compaction finished without reduction")
	case tidyEased:
		log.Info().Msg("Pre-reply compaction succeeded")
		if err := store.Coordination().ResetHygiene(context.WithoutCancel(ctx), key); err != nil {
			log.Warn().Err(err).Msg("Failed to reset compaction failure streak")
		}
		// A summary that still leaves the session near the context window lets the next reply overflow it.
		if limits.Window > 0 && float64(tidied.Remaining) >= float64(limits.Window)*tidyCrowded {
			log.Warn().Int("window", limits.Window).Msg("The chat stays near the context window after its summary")
		}
	case tidyFailure:
		streak, err := store.Coordination().IncrementHygiene(context.WithoutCancel(ctx), key)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to increment compaction failure streak")
			streak = 1
		}
		wait := rest(link.Config.GetDuration(gatewayconfig.CleanupCooldown), streak)
		log.Warn().Int("failures", streak).Dur("wait", wait).Str("why", why).Msg("Pre-reply compaction failed")
		heldOff(ctx, store, session, wait, why)
	case tidyFruitless:
		log.Info().Dur("wait", tidyRetry).Msg("Pre-reply compaction produced no reduction")
		heldOff(ctx, store, session, tidyRetry, why)
	}
	if told != "" {
		g.warned(ctx, link, r, told, false)
	}
	// A summary that only worked because another model stood in is reported, or the broken setting stays unnoticed.
	if helper := strings.TrimSpace(tidied.Helper); told == "" && tidied.Stored && helper != "" {
		why := ""
		if said := strings.TrimSpace(strs.Line(tidied.HelperWhy)); said != "" {
			why = " (" + strings.TrimSuffix(said, ".") + ")"
		}
		g.warned(ctx, link, r, fmt.Sprintf(tidyHelper, helper, why), false)
	}
}

// heldOff records a compaction cooldown in the session store.
func heldOff(ctx context.Context, store sessions.Store, session string, wait time.Duration, why string) {
	if wait <= 0 {
		return
	}
	store.RecordCooldown(context.WithoutCancel(ctx), session, time.Now().Add(wait), why)
}

// warned posts a compaction warning to the chat unless quiet warnings are enabled.
func (g *Gateway) warned(ctx context.Context, link *Link, r *route, text string, fades bool) {
	if link.shows(gatewayconfig.LeafQuietWarnings, false) {
		return
	}
	// A bot the chat answers would take the warning for a message to answer, so it is told nothing icebath says by itself.
	r.mu.Lock()
	bot := r.User.Bot
	r.mu.Unlock()
	if bot {
		return
	}
	if fades {
		g.brief(ctx, link, r, text)
		return
	}
	g.tell(ctx, link, r, text)
}

// Untidied describes a chat in cooldown after a failed pre-reply compaction.
type Untidied struct {
	// Platform title and chat display label (title, sender name, or ID).
	App, Chat string
	// Consecutive compaction failures.
	Failures int
	// Most recent failure reason and cooldown expiration (empty/zero after cooldown expires).
	Why   string
	Until time.Time
}

// Untidied returns chats in cfg's profile with active pre-reply compaction failure streaks.
func (g *Gateway) Untidied(ctx context.Context, cfg *config.Config) ([]Untidied, error) {
	store, err := g.store(cfg)
	if err != nil {
		return nil, err
	}
	streaks, err := store.Coordination().HygieneStreaks(ctx, sessions.ChatNamespace(cfg.Profile()))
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
			if until, why, err := store.ActiveCooldown(ctx, kept.Session, time.Now()); err == nil && !until.IsZero() {
				chat.Why, chat.Until = why, until
			}
			out = append(out, chat)
		}
	}
	slices.SortFunc(out, func(a, b Untidied) int { return cmp.Or(cmp.Compare(a.App, b.App), cmp.Compare(a.Chat, b.Chat)) })
	return out, nil
}
