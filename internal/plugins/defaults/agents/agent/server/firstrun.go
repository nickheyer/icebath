package server

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	setupconfig "github.com/nickheyer/icebath/v2/internal/setup/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The model new sessions of the profile answer with as it would be routed now, read from what is kept alone: nothing renewed, probed or
// written, so the first run looks at it without sending anything anywhere
func (a *Agent) NewChats(cfg *config.Config) (provider.Instance, provider.Route, error) {
	return a.routeModelBy(cfg, "", cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model), a.looking())
}

// What a try of the model new sessions answer with came to
type Tried struct {
	Instance provider.Instance
	Route    provider.Route
	// How long the whole reply took
	Took time.Duration
	// Model the provider says served it, which a router may pick other than the one asked for
	Served string
	// What it answered, and the tokens it took; nil when the provider said nothing of them
	Text  string
	Usage *provider.Usage
}

// Asks the model new sessions of the profile answer with for one word and waits for the whole reply, as a try the person asked for: how long
// it took, the model that served it and the tokens it took, which the cost of the try is made of
func (a *Agent) TryNewChats(ctx context.Context, cfg *config.Config) (Tried, error) {
	instance, route, err := a.routeModel(cfg, "", cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model))
	tried := Tried{Instance: instance, Route: route}
	if err != nil {
		return tried, err
	}
	if route.Model == "" {
		return tried, fmt.Errorf("No model is set for %s. Pick one in /setup model.", instance.Label())
	}
	client, err := a.transports.Client(route)
	if err != nil {
		return tried, err
	}
	began := time.Now()
	request := &provider.Request{Model: route.Model, MaxTokens: 16, Config: cfg, Source: "setup",
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Reply with the one word ok."}}}
	response, err := client.Stream(ctx, request, func(provider.StreamEvent) error { return nil })
	if err != nil {
		return tried, err
	}
	tried.Took, tried.Served, tried.Usage = time.Since(began), cmp.Or(response.Model, route.Model), response.Usage
	if response.Message != nil {
		tried.Text = response.Message.GetText()
	}
	return tried, nil
}

// What the model is asked to do of a first-contact note before anything the note asks, so a real first task is never put off for it
const contactFirst = "If this message is itself a real request or task, DO THE TASK FIRST -- call whatever tools it needs -- and only then, " +
	"in the closing sentences of that same reply, do what this note asks. Never let this note replace or skip work the user actually asked " +
	"for. "

// Note of the install's very first message once the offer to learn about the person was made or is off
const contactIntro = "[System note: This is the user's very first message ever. " + contactFirst + "What this note asks: briefly " +
	"introduce yourself and mention that /help shows available commands, in one or two sentences.]"

// Note of the install's very first message that offers, once, to learn about the person, asking before any look-up
const contactOffer = "[System note: This is the user's very first message ever. " + contactFirst + "What this note asks: after a " +
	"one-sentence introduction (mention /help shows commands), OFFER -- do not assume -- to build a short profile of them so you can be " +
	"more useful, and explain they can decline or do it later. If and ONLY IF they accept:\n" +
	"  1. Ask for whatever they're comfortable sharing (name, what they do, how they like you to work). Volunteered facts come first.\n" +
	"  2. Before ANY external lookup, say what you intend to look up and get explicit consent for that step. Never read their connected " +
	"accounts (email, calendar, etc.) silently -- ask each time.\n" +
	"  3. With consent, you may use web search to confirm public details (e.g. employer, public profiles) from the data points they gave.\n" +
	"  4. Save each confirmed, durable fact with the memory tool for the user -- keep entries compact and high-signal.\n" +
	"If they decline at any point, stop immediately and continue normally. Keep the whole exchange light and conversational, not an " +
	"interrogation.]"

// The note the install's very first message a person writes goes with: the agent says hello and, while Learn about you asks and it was
// not offered before, offers once to learn about the person. Empty for every other message: one of a session that holds messages, one
// a run, a subagent or the agent itself sent, one of a group chat of a chat app, or one of a profile that holds sessions already
func (a *Agent) firstContact(ctx context.Context, store sessions.Store, r *run, q queued, session *sessionsv1.Session,
	history []*sessionsv1.Message) string {
	if len(history) > 0 || q.text == "" || q.notice || q.auto || q.hidden || r.subagent() != nil || r.oneshot || r.finite.Load() {
		return ""
	}
	if chat := session.GetPeer().GetChatType(); chat != "" && chat != gateway.Direct {
		return ""
	}
	profile := a.config.In(r.profileName())
	earlier, _, err := store.List(ctx, &sessionsv1.Filter{Limit: 2, Profile: profile.Profile(), IncludeArchived: true, IncludeHidden: true,
		IncludeChildren: true})
	if err != nil || slices.ContainsFunc(earlier, func(s *sessionsv1.Session) bool { return s.GetId() != r.sessionID() }) {
		return ""
	}
	seen := profile.GetStringSlice(setupconfig.Seen)
	if profile.GetString(setupconfig.ProfileOffer) == setupconfig.ProfileOff || slices.Contains(seen, setupconfig.TipProfile) {
		return contactIntro
	}
	// The offer is made once: kept as told before it goes, so a second window's first message at the same time says hello alone
	if err := profile.Change(setupconfig.Seen, append(slices.Clone(seen), setupconfig.TipProfile)); err != nil {
		log.Warn().Err(err).Msg("That the offer to learn about the person was made could not be kept, so it is not made")
		return contactIntro
	}
	return contactOffer
}
