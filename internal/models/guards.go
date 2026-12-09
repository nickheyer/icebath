package models

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds of the warnings the host's own guards give, which an answer and the settings name them by
const (
	// Expensive is a model priced past the limits of Model safeguards.
	Expensive = "expensive"
	// Deprecated is a model its provider's listing or the models.dev registry marks as deprecated.
	Deprecated = "deprecated"
	// Switch is a switch of a session's model while the session has many tokens, which the new model reads again uncached.
	Switch = "switch"
)

// One model picked, as the guards are asked about it before it takes effect
type Pick struct {
	// Route the pick lands on: the provider of the profile, its kind, the model and its address
	Route provider.Route
	// Tokens the session the pick is for holds as its last request was measured; 0 for a pick of no session, or of one that holds none
	Held int
	// Model the session ran on before the pick, empty for none
	From string
}

// What a guard says of a pick, which a user confirms before the pick takes effect
type Warning struct {
	// Guard that says it: one of the host's kinds, or a word of the plugin that brings the guard
	Kind string
	// Heading of the confirmation, such as Expensive model
	Title string
	// What is wrong with the pick, whole sentences, the prices and sizes in them
	Text string
	// Lasting is true when the user may stop being asked about the model, which adds it to Approved models.
	Lasting bool
	// The settings never allow it: refused whoever answers
	Never bool
	// A run nobody can ask goes ahead on it, as the settings allow
	Unasked bool
}

// Registrant that says what is wrong with a model picked before the pick takes effect, nothing for a pick it has nothing against. A
// registrant that only guards answers Models with nothing
type Guard interface {
	Guard(ctx context.Context, env *Env, pick Pick) []Warning
}

// Registrants that guard a pick on the route: those of every kind, and those of the route's kind or of the kind that claims its address
func (m *Models) guards(route provider.Route) []Guard {
	var out []Guard
	claimed, looked := "", false
	for _, registrant := range m.root().registrants.All() {
		guard, ok := registrant.(Guard)
		if !ok {
			continue
		}
		if kinds := registrant.Kinds(); kinds != nil && !slices.Contains(kinds, route.Spec) {
			if !looked && route.BaseURL != "" {
				claimed = m.claimed(route.BaseURL)
			}
			looked = true
			if claimed == "" || !slices.Contains(kinds, claimed) {
				continue
			}
		}
		out = append(out, guard)
	}
	return out
}

// What the guards say of one pick, and the token a confirmation of it carries
type Guarded struct {
	Pick     Pick
	Warnings []Warning
	// Made of the profile, the pick and the kinds warned of: a confirmation that carries it confirms this very pick alone. Empty when
	// nothing was said
	Token string
}

// The kinds warned of, in the order said
func (g Guarded) Kinds() []string {
	kinds := make([]string, len(g.Warnings))
	for i, w := range g.Warnings {
		kinds[i] = w.Kind
	}
	return kinds
}

// Heading of the confirmation: the warning's own when there is one, otherwise one for them all
func (g Guarded) Title() string {
	if len(g.Warnings) == 1 {
		return g.Warnings[0].Title
	}
	return "Model warnings"
}

// Words of every warning, one after another, each under its heading when there are several
func (g Guarded) Text() string {
	if len(g.Warnings) == 1 {
		return g.Warnings[0].Text
	}
	parts := make([]string, len(g.Warnings))
	for i, w := range g.Warnings {
		parts[i] = w.Title + ": " + w.Text
	}
	return strings.Join(parts, "\n\n")
}

// Whether the token confirms the pick: given, and made for this very pick and its warnings
func (g Guarded) Confirmed(token string) bool {
	return token != "" && token == g.Token
}

// Whether a user may have the guards stop asking about the model: some warning lasts, and none is refused whatever the answer
func (g Guarded) Lasting() bool {
	return slices.ContainsFunc(g.Warnings, func(w Warning) bool { return w.Lasting }) && len(g.Never()) == 0
}

// Warnings the settings never allow, which refuse the pick whoever answers
func (g Guarded) Never() []Warning {
	return slices.DeleteFunc(slices.Clone(g.Warnings), func(w Warning) bool { return !w.Never })
}

// Warnings that stop a run nobody can ask: every one but those the settings let such a run go ahead on
func (g Guarded) Stopping() []Warning {
	return slices.DeleteFunc(slices.Clone(g.Warnings), func(w Warning) bool { return w.Unasked && !w.Never })
}

// The pick as a user reads it: the model, and the provider it runs on
func (g Guarded) Picked() string {
	if g.Pick.Route.Provider == "" {
		return g.Pick.Route.Model
	}
	return g.Pick.Route.Model + " on " + g.Pick.Route.Provider
}

// Why the pick does not take effect where nobody can confirm it, or where the settings never allow it, as one sentence or more a person
// reads. The warnings said after it
func (g Guarded) Refusal(warnings []Warning, unattended bool) string {
	var out strings.Builder
	switch {
	case len(Guarded{Warnings: warnings}.Never()) > 0:
		fmt.Fprintf(&out, "%s is not used: Model safeguards in /settings never allow it.", g.Picked())
	case unattended:
		fmt.Fprintf(&out, "%s is not used: nobody is here to confirm it. Pick it yourself once, and answer that icebath should stop asking "+
			"about it, or change Model safeguards in /settings.", g.Picked())
	default:
		fmt.Fprintf(&out, "%s is not used.", g.Picked())
	}
	for _, w := range warnings {
		out.WriteString("\n\n" + w.Title + ": " + w.Text)
	}
	return out.String()
}

// What every guard says of the pick on the profile of the settings, in the order they were registered. What a person had stop for the
// model left out. A guard that panics says nothing, with a line in the log, so a pick never breaks on one
func (m *Models) Guards(ctx context.Context, cfg *config.Config, pick Pick) Guarded {
	accepted := Accepted(cfg, pick.Route)
	var warnings []Warning
	for _, w := range m.Warned(ctx, cfg, pick) {
		if w.Lasting && accepted && !w.Never {
			continue
		}
		warnings = append(warnings, w)
	}
	g := Guarded{Pick: pick, Warnings: warnings}
	if len(warnings) > 0 {
		g.Token = token(cfg, pick, g.Kinds())
		m.tally.warned(g.Kinds())
	}
	return g
}

// Why a route that settings or a task chose, where nobody is asked, may not be used: a warning the settings never allow, or one a run
// nobody watches may not go ahead on. nil when it may. Every door that picks a model from settings asks it: subagents, a mixture's acting
// model and advisers, helper models and the voice mode model
func (m *Models) Unattended(ctx context.Context, cfg *config.Config, route provider.Route, from string) error {
	if m == nil || route.Model == "" {
		return nil
	}
	g := m.Guards(ctx, cfg, Pick{Route: route, From: from})
	if len(g.Warnings) == 0 {
		return nil
	}
	if never := g.Never(); len(never) > 0 {
		m.Answered(g, AnsweredRefused)
		return errors.New(g.Refusal(never, true))
	}
	if stopping := g.Stopping(); len(stopping) > 0 {
		m.Answered(g, AnsweredRefused)
		return errors.New(g.Refusal(stopping, true))
	}
	m.Answered(g, AnsweredOnce)
	return nil
}

// What every guard says of the pick, what a person had stop for the model among it: what the profile uses that a guard warns of, as the
// audit and the doctor read it
func (m *Models) Warned(ctx context.Context, cfg *config.Config, pick Pick) []Warning {
	env := m.env(cfg, pick.Route, false)
	var warnings []Warning
	for _, guard := range m.guards(pick.Route) {
		warnings = append(warnings, guarding(ctx, guard, env, pick)...)
	}
	return warnings
}

// What one guard says, nothing when it panics
func guarding(ctx context.Context, guard Guard, env *Env, pick Pick) (warnings []Warning) {
	defer func() {
		if p := recover(); p != nil {
			log.Warn().Msgf("A model guard failed on %s and was skipped: %v", pick.Route.Model, p)
			warnings = nil
		}
	}()
	return guard.Guard(ctx, env, pick)
}

// What a confirmation of the pick carries: a digest of the profile, the route, the session's model before it and the kinds warned of
func token(cfg *config.Config, pick Pick, kinds []string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{cfg.Profile(), pick.Route.Provider, pick.Route.Spec, pick.Route.Model,
		pick.Route.BaseURL, pick.From, strings.Join(kinds, ",")}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// Accepted reports whether the user had the guards stop asking about the route's model: Approved models lists it with its provider, or
// without a provider.
func Accepted(cfg *config.Config, route provider.Route) bool {
	for _, item := range cfg.GetStringSlice(modelsconfig.GuardAccepted) {
		named, model := providerconfig.Split(item, func(id string) bool { return id == route.Provider })
		if strings.EqualFold(model, route.Model) && (named == "" || named == route.Provider) {
			return true
		}
	}
	return false
}

// Allow saves that the user had the guards stop asking about the pick's model, by adding it to Approved models with its provider.
func (m *Models) Allow(cfg *config.Config, g Guarded) error {
	route := g.Pick.Route
	if route.Model == "" || Accepted(cfg, route) {
		return nil
	}
	kept := append(cfg.GetStringSlice(modelsconfig.GuardAccepted), providerconfig.Pair(route.Provider, route.Model))
	if err := cfg.Set(modelsconfig.GuardAccepted, kept); err != nil {
		return fmt.Errorf("icebath could not keep that it should stop asking about %s. %w", g.Picked(), err)
	}
	return nil
}

// Answers a user gave the guards, as Answered counts them
const (
	// The pick went ahead once confirmed, this time
	AnsweredOnce = "once"
	// The pick went ahead, and the model is not asked about again
	AnsweredAlways = "always"
	// The user kept what they had
	AnsweredNo = "no"
	// Nobody could be asked, or the settings never allow it, so the pick was refused
	AnsweredRefused = "refused"
)

// Counts an answer to what the guards said, by the kinds they warned of
func (m *Models) Answered(g Guarded, answer string) {
	m.tally.answer(g.Kinds(), answer)
}

// Warnings the guards gave and the answers they had in this process, by kind, and by kind and answer
func (m *Models) Tallies() (map[string]int, map[[2]string]int) {
	return m.tally.read()
}

// What the guards of this process said and were answered
type tally struct {
	mu       sync.Mutex
	warnings map[string]int
	answers  map[[2]string]int
}

func (t *tally) warned(kinds []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.warnings == nil {
		t.warnings = map[string]int{}
	}
	for _, kind := range kinds {
		t.warnings[kind]++
	}
}

func (t *tally) answer(kinds []string, answer string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.answers == nil {
		t.answers = map[[2]string]int{}
	}
	for _, kind := range kinds {
		t.answers[[2]string{kind, answer}]++
	}
}

func (t *tally) read() (map[string]int, map[[2]string]int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	warnings := make(map[string]int, len(t.warnings))
	for kind, n := range t.warnings {
		warnings[kind] = n
	}
	answers := make(map[[2]string]int, len(t.answers))
	for key, n := range t.answers {
		answers[key] = n
	}
	return warnings, answers
}

// registerGuards registers the guards' settings and the host's own guards, before any a plugin brings.
func (m *Models) registerGuards(cfg *config.Config) {
	modelsconfig.Guards(cfg, providerconfig.PickModel)
	m.Register(ownGuards{})
}

// ownGuards are the host's own guards: an expensive model, a deprecated model, and the switch of a session that has many tokens.
type ownGuards struct{}

func (ownGuards) Kinds() []string { return nil }

func (ownGuards) Guard(ctx context.Context, env *Env, pick Pick) []Warning {
	var out []Warning
	if w, ok := env.Host.expensive(ctx, env.Config, pick); ok {
		out = append(out, w)
	}
	if w, ok := env.Host.deprecated(ctx, env.Config, pick); ok {
		out = append(out, w)
	}
	if w, ok := env.Host.switched(ctx, env.Config, pick); ok {
		out = append(out, w)
	}
	return out
}

// expensive returns the warning of a model priced past the limits, from a price icebath trusts: one the provider's own listing or the
// models.dev registry states, never a subscription's, nor one the models listing at an address no plugin lists for states of itself.
func (m *Models) expensive(ctx context.Context, cfg *config.Config, pick Pick) (Warning, bool) {
	if !cfg.GetBool(modelsconfig.GuardExpensive) || pick.Route.Model == "" {
		return Warning{}, false
	}
	route := pick.Route
	spec := m.Spec(route)
	var price provider.Price
	priced, source := false, ""
	if !spec.Included {
		if found, ok := m.pricing(ctx, cfg, route, true); ok && (found.source == FromProvider || found.source == FromDev) {
			price, priced, source = found.price.At(time.Now()), true, priceSource(found, spec)
		}
	}
	input, output := guardLimits(cfg)
	return Costly(route.Model, price, priced, source, input, output)
}

// guardLimits returns the limits of Model safeguards on the profile, in dollars for a million tokens read and for a million written.
func guardLimits(cfg *config.Config) (input, output float64) {
	return cast.ToFloat64(cfg.Get(modelsconfig.GuardInput)), cast.ToFloat64(cfg.Get(modelsconfig.GuardOutput))
}

// overLimits returns the expensive guard's test of the models of the route's provider for a choice made without asking the user: a model
// whose stated price is past a limit of Model safeguards, unless the user had the guards stop asking about it. It tests whether or not the
// guard asks, and for a subscription too, whose allowance a pricier model spends sooner
func overLimits(cfg *config.Config, route provider.Route) func(provider.Facts) bool {
	input, output := guardLimits(cfg)
	now := time.Now()
	return func(row provider.Facts) bool {
		if row.Price == nil || Accepted(cfg, provider.Route{Provider: route.Provider, Model: row.ID}) {
			return false
		}
		_, over := Costly(row.ID, row.Price.At(now), true, "", input, output)
		return over
	}
}

// priceSource returns a price's source in words a user reads.
func priceSource(found pricing, spec provider.Spec) string {
	if found.source == FromDev {
		return "models.dev"
	}
	return spec.Label() + "'s model list"
}

// Costly returns the warning of a model whose known price is strictly past either limit, in dollars for a million tokens. A price at the
// limit is not past it, and a price that is not known never warns.
func Costly(model string, price provider.Price, priced bool, source string, input, output float64) (Warning, bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		return Warning{}, false
	}
	in, out := rat(price.Input, priced), rat(price.Output, priced)
	over := func(cost *big.Rat, limit float64) bool {
		bound, ok := new(big.Rat).SetString(strconv.FormatFloat(limit, 'f', -1, 64))
		return cost != nil && ok && cost.Cmp(bound) > 0
	}
	if !over(in, input) && !over(out, output) {
		return Warning{}, false
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%s costs %s a million tokens read and %s a million written, over the %s and %s limits set in Model safeguards.", model,
		dollars(in), dollars(out), dollars(ratOf(input)), dollars(ratOf(output)))
	if price.Threshold > 0 && price.Above != nil {
		fmt.Fprintf(&text, " When a request has more than %s tokens, the full request costs %s and %s.", strs.Thousands(price.Threshold),
			dollars(rat(price.Above.Input, true)), dollars(rat(price.Above.Output, true)))
	}
	if source != "" {
		fmt.Fprintf(&text, " The prices come from %s.", source)
	}
	text.WriteString(" Go ahead only if you mean to use this model.")
	return Warning{Kind: Expensive, Title: "Expensive model", Text: text.String(), Lasting: true}, true
}

// rat returns the price of a token as an exact number. It is nil when the price is not known.
func rat(price string, known bool) *big.Rat {
	if !known || strings.TrimSpace(price) == "" {
		return nil
	}
	r, ok := new(big.Rat).SetString(strings.TrimSpace(price))
	if !ok {
		return nil
	}
	return r
}

func ratOf(v float64) *big.Rat {
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(v, 'f', -1, 64))
	return r
}

// dollars returns a price as a user reads it, in dollars to two places, or "an unknown price" when it is not known.
func dollars(r *big.Rat) string {
	if r == nil {
		return "an unknown price"
	}
	return "$" + fixed(r, 2)
}

// deprecated returns the warning of a model that its provider's listing or the models.dev registry marks as deprecated.
func (m *Models) deprecated(ctx context.Context, cfg *config.Config, pick Pick) (Warning, bool) {
	if !cfg.GetBool(modelsconfig.GuardDeprecated) || pick.Route.Model == "" {
		return Warning{}, false
	}
	return Retiring(pick.Route.Model, m.Facts(ctx, cfg, pick.Route))
}

// Retiring returns the warning of a model whose facts mark it as deprecated. It does not warn for a model no source marks.
func Retiring(model string, facts provider.Facts) (Warning, bool) {
	model = strings.TrimSpace(model)
	if model == "" || !facts.Deprecated {
		return Warning{}, false
	}
	text := fmt.Sprintf("%s is marked as deprecated by its provider's model list or by models.dev, so the provider may stop serving it soon. "+
		"Go ahead only if you mean to use this model.", model)
	return Warning{Kind: Deprecated, Title: "Deprecated model", Text: text, Lasting: true}, true
}

// switched returns the warning of a switch of a session's model while the session has many tokens, with the cost of reading them again
// at the new model's prices.
func (m *Models) switched(ctx context.Context, cfg *config.Config, pick Pick) (Warning, bool) {
	w, ok := Switching(pick.Held, cfg.GetInt(modelsconfig.GuardSwitch), pick.From, pick.Route.Model)
	if !ok {
		return w, false
	}
	found, priced := m.pricing(ctx, cfg, pick.Route, true)
	if !priced || m.Spec(pick.Route).Included {
		return w, true
	}
	price := found.price.At(time.Now())
	rate := price.Input
	if price.Threshold > 0 && price.Above != nil && pick.Held > price.Threshold {
		rate = price.Above.Input
		w.Text += fmt.Sprintf(" That is past the %s tokens from which %s costs %s a million tokens read and %s written.",
			strs.Thousands(price.Threshold), pick.Route.Model, dollars(rat(price.Above.Input, true)), dollars(rat(price.Above.Output, true)))
	}
	if per := rat(rate, true); per != nil {
		cost := new(big.Rat).Mul(big.NewRat(int64(pick.Held), 1_000_000), per)
		w.Text += fmt.Sprintf(" Reading it again costs about %s.", CostLabel(cost))
	}
	return w, true
}

// Switching returns the warning of a switch of a session's model to another while the session has at least the threshold of tokens,
// which the new model reads again uncached. It does not warn for an unmeasured session, a threshold of 0, an empty model, or the model
// the session already runs on.
func Switching(held, threshold int, from, to string) (Warning, bool) {
	to, from = strings.TrimSpace(to), strings.TrimSpace(from)
	if held <= 0 || threshold <= 0 || held < threshold || to == "" || from != "" && to == from {
		return Warning{}, false
	}
	text := fmt.Sprintf("This session has about %s tokens. %s reads all of them again at the next reply without a cache, because providers "+
		"keep a separate cache for each model: a one-time cost at the full input price. Model switch threshold in /settings, now %s, sets "+
		"when this is asked, and 0 never asks.", strs.Thousands(held), to, strs.Thousands(threshold))
	return Warning{Kind: Switch, Title: "Large switch", Text: text}, true
}
