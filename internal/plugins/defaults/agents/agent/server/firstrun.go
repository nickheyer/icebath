package server

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	setupconfig "github.com/lotekrelay/icebath/v2/internal/setup/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// NewChats resolves the model and route for new sessions using a read-only lookup without refreshing credentials.
func (a *Agent) NewChats(cfg *config.Config) (provider.Instance, provider.Route, error) {
	return a.routeModelBy(cfg, "", cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model), a.looking())
}

// Tried holds the result of a connectivity probe against the default new-chat model.
type Tried struct {
	Instance provider.Instance
	Route    provider.Route
	// Total round-trip duration of the probe.
	Took time.Duration
	// Model name reported by the provider, which may differ from the requested model.
	Served string
	// Response text and token usage, or nil if unavailable.
	Text  string
	Usage *provider.Usage
}

// TryNewChats sends a single-word probe to the default new-chat model and returns timing, model, and usage details.
func (a *Agent) TryNewChats(ctx context.Context, cfg *config.Config) (Tried, error) {
	instance, route, err := a.routeModel(cfg, "", cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model))
	tried := Tried{Instance: instance, Route: route}
	if err != nil {
		return tried, err
	}
	if route.Model == "" {
		return tried, fmt.Errorf("No model is set for %s. Pick a model in /setup model.", instance.Label())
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

// contactFirst instructs the model to fulfill real user requests before performing first-contact onboarding.
const contactFirst = "If this message is itself a real request or task, DO THE TASK FIRST -- call whatever tools it needs -- and only then, " +
	"in the closing sentences of that same reply, do what this note asks. Never let this note replace or skip work the user actually asked " +
	"for. "

// contactIntro is injected on the install's first user message when profile onboarding is off or the agent already offered it.
const contactIntro = "[System note: This is the user's very first message ever. " + contactFirst + "This note asks: briefly " +
	"introduce yourself and mention that /help shows available commands, in one or two sentences.]"

// contactOffer is injected on the install's first user message to offer optional user profile onboarding.
const contactOffer = "[System note: This is the user's very first message ever. " + contactFirst + "This note asks: after a " +
	"one-sentence introduction (mention /help shows commands), OFFER -- do not assume -- to build a short user profile so you can be " +
	"more useful, and explain they can decline or do it later. If and ONLY IF they accept:\n" +
	"  1. Ask for whatever they're comfortable sharing (name, what they do, how they like you to work). Volunteered facts come first.\n" +
	"  2. Before ANY external lookup, say what you intend to look up and get explicit consent for that step. Never read their connected " +
	"accounts (email, calendar, etc.) silently -- ask each time.\n" +
	"  3. With consent, you may use web search to confirm public details (e.g. employer, public profiles) from the data points they gave.\n" +
	"  4. Save each confirmed, durable fact with the memory tool for the user -- keep entries compact and high-signal.\n" +
	"If they decline at any point, stop immediately and continue normally. Keep the entire exchange light and conversational, not an " +
	"interrogation.]"

// firstContact returns the onboarding system note for the install's very first user message, or empty for subsequent or automated messages.
func (a *Agent) firstContact(ctx context.Context, store sessions.Store, r *run, q queued, session *sessionsv1.Session,
	history []*sessionsv1.Message) string {
	// A message an integration sent is nobody's first contact.
	if len(history) > 0 || q.text == "" || q.notice || q.auto || q.hidden || q.waiting || r.subagent() != nil || r.oneshot || r.finite.Load() {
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
	if profile.GetString(setupconfig.ProfileOffer) == setupconfig.ProfileOff || slices.Contains(seen, setupconfig.OfferProfile) {
		return contactIntro
	}
	// Record the offer in setup.seen before returning contactOffer so concurrent first messages do not repeat it.
	if err := profile.Change(setupconfig.Seen, append(slices.Clone(seen), setupconfig.OfferProfile)); err != nil {
		log.Warn().Err(err).Msg("Could not persist profile offer state, skipping onboarding offer")
		return contactIntro
	}
	return contactOffer
}
