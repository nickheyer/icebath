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
	// A model priced past the limits of Model guards
	Expensive = "expensive"
	// A model on a tier whose provider may train on what is sent
	Training = "training"
	// A switch of the model of a session that holds many tokens, which the new model reads again uncached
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

// What a guard says of a pick, which a person confirms before the pick takes effect
type Warning struct {
	// Guard that says it: one of the host's kinds, or a word of the plugin that brings the guard
	Kind string
	// Heading of the confirmation, such as Expensive model
	Title string
	// What is wrong with the pick, whole sentences, the prices and sizes in them
	Text string
	// A person may have it never asked of the model again, which Models not asked about keeps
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

// Registrants that guard picks
func (r *Registry) guards() []Guard {
	var out []Guard
	for _, registrant := range r.root().registrants {
		if guard, ok := registrant.(Guard); ok {
			out = append(out, guard)
		}
	}
	return out
}

// What the guards say of one pick, and the token a confirmation of it carries
type Guarded struct {
	Pick     Pick
	Warnings []Warning
	// Made of the profile, the pick and the kinds warned of: a confirmation that carries it confirms this very pick alone; empty when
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

// Heading of the confirmation: the warning's own when there is one, else one for them all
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

// Whether a person may have the guards stop asking about the model: some warning lasts, and none is refused whatever the answer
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

// The pick as a person reads it: the model, and the provider it runs on
func (g Guarded) Picked() string {
	if g.Pick.Route.Provider == "" {
		return g.Pick.Route.Model
	}
	return g.Pick.Route.Model + " on " + g.Pick.Route.Provider
}

// Why the pick does not take effect where nobody can confirm it, or where the settings never allow it, as one sentence or more a person
// reads; the warnings said after it
func (g Guarded) Refusal(warnings []Warning, unattended bool) string {
	var out strings.Builder
	switch {
	case len(Guarded{Warnings: warnings}.Never()) > 0:
		fmt.Fprintf(&out, "%s is not used: Model guards in /settings never allow it.", g.Picked())
	case unattended:
		fmt.Fprintf(&out, "%s is not used: nobody is here to confirm it. Pick it yourself once, and answer that icebath should stop asking "+
			"about it, or change Model guards in /settings.", g.Picked())
	default:
		fmt.Fprintf(&out, "%s is not used.", g.Picked())
	}
	for _, w := range warnings {
		out.WriteString("\n\n" + w.Title + ": " + w.Text)
	}
	return out.String()
}

// What every guard says of the pick on the profile of the settings, in the order they were registered; what a person had stop for the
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
// nobody watches may not go ahead on; nil when it may. Every door that picks a model from settings asks it: subagents, a mixture's acting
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
	for _, guard := range m.Registry.guards() {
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

// Whether a person had the guards stop asking about the route's model: Models not asked about names it with its provider, or alone
func Accepted(cfg *config.Config, route provider.Route) bool {
	for _, item := range cfg.GetStringSlice(modelsconfig.GuardAccepted) {
		named, model := providerconfig.Split(item, func(id string) bool { return id == route.Provider })
		if strings.EqualFold(model, route.Model) && (named == "" || named == route.Provider) {
			return true
		}
	}
	return false
}

// Keeps that a person had the guards stop asking about the model of the pick, adding it to Models not asked about with its provider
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

// Answers a person gave the guards, as Answered counts them
const (
	// The pick went ahead once confirmed, this time
	AnsweredOnce = "once"
	// The pick went ahead, and the model is not asked about again
	AnsweredAlways = "always"
	// The person kept what they had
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

// Registers the settings of the guards and the host's own guards, before any a plugin brings
func (m *Models) registerGuards(cfg *config.Config) {
	modelsconfig.Guards(cfg, providerconfig.PickModel)
	m.Register(ownGuards{})
}

// The host's own guards: an expensive model, a data-training tier, and the switch of a session that holds many tokens
type ownGuards struct{}

func (ownGuards) Models(context.Context, *config.Config, provider.Route) ([]string, bool) {
	return nil, false
}

func (ownGuards) Guard(ctx context.Context, env *Env, pick Pick) []Warning {
	var out []Warning
	if w, ok := env.Host.expensive(ctx, env.Config, pick); ok {
		out = append(out, w)
	}
	if w, ok := trained(env.Config, pick); ok {
		out = append(out, w)
	}
	if w, ok := env.Host.switched(ctx, env.Config, pick); ok {
		out = append(out, w)
	}
	return out
}

// Warning of a model priced past the limits, from a price icebath can trust: that of a kind that publishes prices or lists them as an
// aggregator, never a subscription nor what a server of a kind with no prices of its own lists of itself, such as one named by address
func (m *Models) expensive(ctx context.Context, cfg *config.Config, pick Pick) (Warning, bool) {
	if !cfg.GetBool(modelsconfig.GuardExpensive) || pick.Route.Model == "" {
		return Warning{}, false
	}
	route := pick.Route
	spec := m.Spec(route)
	billing := m.priceSpec(route)
	// A kind with no prices of its own to trust is not asked for any: what its server lists of itself says nothing
	listed := len(billing.Prices) > 0 || billing.ListPrices != "" || spec.Aggregator
	var price provider.Price
	priced, source := false, ""
	if listed && !spec.Included {
		if found, ok := m.pricing(ctx, cfg, route); ok && found.source != FromNowhere {
			price, priced, source = found.price, true, priceSource(found, spec)
		}
	}
	return Costly(route.Model, price, priced, source, cast.ToFloat64(cfg.Get(modelsconfig.GuardInput)),
		cast.ToFloat64(cfg.Get(modelsconfig.GuardOutput)))
}

// Where a price came from as a person reads it
func priceSource(found pricing, spec provider.Spec) string {
	switch {
	case found.version == "models.dev":
		return "models.dev"
	case found.source == FromPriceList:
		return "the published prices of " + spec.Label()
	case spec.Aggregator:
		return "the list of models of " + spec.Label()
	}
	return "the provider's list of models"
}

// The model OpenRouter lists that people pick when they mean a far cheaper one, warned of whatever its price
const (
	confusingModel = "openai/gpt-5.5-pro"
	meantModel     = "openai/gpt-5.5"
)

// Warning of a model whose known price is past either limit, in dollars a million tokens, strictly past it: a price at the limit is no
// warning, nor one that is not known; the one model often picked by mistake warns whatever it costs. Alpha's rule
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
	confusing := strings.EqualFold(model, confusingModel)
	if !over(in, input) && !over(out, output) && !confusing {
		return Warning{}, false
	}
	var text strings.Builder
	switch {
	case in != nil || out != nil:
		fmt.Fprintf(&text, "%s costs %s a million tokens read and %s a million written, past the limits of %s and %s that Model guards "+
			"set.", model, dollars(in), dollars(out), dollars(ratOf(input)), dollars(ratOf(output)))
		if price.Threshold > 0 && price.Above != nil {
			fmt.Fprintf(&text, " Once a request holds more than %s tokens, all of it costs %s and %s.", strs.Thousands(price.Threshold),
				dollars(rat(price.Above.Input, true)), dollars(rat(price.Above.Output, true)))
		}
		if source != "" {
			fmt.Fprintf(&text, " The prices are those of %s.", source)
		}
	default:
		fmt.Fprintf(&text, "%s is a model people often pick by mistake, and it costs far more than most.", model)
	}
	if confusing {
		fmt.Fprintf(&text, " Did you mean %s?", meantModel)
	}
	text.WriteString(" Go ahead only if you mean to use this model.")
	return Warning{Kind: Expensive, Title: "Expensive model", Text: text.String(), Lasting: true}, true
}

// Price of a token as an exact number, nil when it is not known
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

// A price as a person reads it, in dollars to two places; unknown for none
func dollars(r *big.Rat) string {
	if r == nil {
		return "an unknown price"
	}
	return "$" + fixed(r, 2)
}

// Warning of a model on a tier that trains on what is sent, as the settings say what such a pick does
func trained(cfg *config.Config, pick Pick) (Warning, bool) {
	mode := strings.ToLower(strings.TrimSpace(cfg.GetString(modelsconfig.GuardTraining)))
	if mode == modelsconfig.TrainingAllow {
		return Warning{}, false
	}
	w, ok := Trains(pick.Route.Model)
	if !ok {
		return Warning{}, false
	}
	w.Never = mode == modelsconfig.TrainingRefuse
	w.Unasked = cfg.GetBool(modelsconfig.GuardTrainingUnattended)
	return w, true
}

// One tier of a provider that trains on what is sent, told by the model's id alone so every provider that serves it is caught
type trainingTier struct {
	match func(model string) bool
	text  func(model string) string
}

// Tiers that train on what is sent, the first that matches saying it. Alpha's rules
var trainingTiers = []trainingTier{{
	// Meta's contributor tier: an id that ends in -contributor or holds contributor as a part between dashes
	match: func(model string) bool {
		return strings.HasSuffix(model, "-contributor") || slices.Contains(strings.Split(model, "-"), "contributor")
	},
	text: func(model string) string {
		return model + " is Meta's contributor tier. Picking it lets Meta use your prompts and the answers to train its future models. It " +
			"costs less, which suits trying things out where training on what you send is fine, but never use it for anything " +
			"confidential, private or sensitive. The same model without -contributor at the end does not train on what you send. Meta's " +
			"prices and limits: https://dev.meta.ai/docs/pricing-rate-limits/. Go ahead only if training on your prompts and the answers " +
			"is fine with you."
	},
}}

// Warning of a model on a tier whose provider may train on what is sent, by the lower case id whatever the provider; a rule that panics
// counts as no match. Alpha's rule
func Trains(model string) (Warning, bool) {
	model = strings.TrimSpace(model)
	lower := strings.ToLower(model)
	if lower == "" {
		return Warning{}, false
	}
	for _, t := range trainingTiers {
		if t.matched(lower) {
			return Warning{Kind: Training, Title: "Data-training tier", Text: t.text(model), Lasting: true}, true
		}
	}
	return Warning{}, false
}

func (t trainingTier) matched(model string) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return t.match(model)
}

// Warning of the switch of a session's model while it holds many tokens, with what reading them again costs at the new model's prices
func (m *Models) switched(ctx context.Context, cfg *config.Config, pick Pick) (Warning, bool) {
	w, ok := Switching(pick.Held, cfg.GetInt(modelsconfig.GuardSwitch), pick.From, pick.Route.Model)
	if !ok {
		return w, false
	}
	found, priced := m.pricing(ctx, cfg, pick.Route)
	if !priced || m.Spec(pick.Route).Included {
		return w, true
	}
	price := found.price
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

// Warning of the switch of a session's model to another while it holds at least the threshold of tokens, which the new model reads again
// uncached; none for no measure, a threshold of 0, no model named or the model the session runs on already. Alpha's rule
func Switching(held, threshold int, from, to string) (Warning, bool) {
	to, from = strings.TrimSpace(to), strings.TrimSpace(from)
	if held <= 0 || threshold <= 0 || held < threshold || to == "" || from != "" && to == from {
		return Warning{}, false
	}
	text := fmt.Sprintf("This session holds about %s tokens. %s reads all of them again at the next reply without a cache, as providers "+
		"keep their caches for each model: a cost at the full input price, once. Large switch warning in /settings, %s now, says when "+
		"this is asked, and 0 never asks.", strs.Thousands(held), to, strs.Thousands(threshold))
	return Warning{Kind: Switch, Title: "Large switch", Text: text}, true
}
