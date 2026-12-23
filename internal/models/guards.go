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

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Built-in guard warning kinds, as ModelWarning.kind and the guard settings name them.
const (
	// Expensive flags a model priced above the Model safeguards limits.
	Expensive = "expensive"
	// Deprecated flags a model marked deprecated by its provider listing or models.dev.
	Deprecated = "deprecated"
	// Switch flags switching to a new model in a session with many cached tokens.
	Switch = "switch"
	// Training flags a model whose vendor may train on the prompts and responses sent to it.
	Training = "training"
)

// Pick describes a candidate model selection evaluated by model guards.
type Pick struct {
	// Route is the target provider, kind, model, and base URL.
	Route provider.Route
	// Held is the token count from the session's last request, or 0 if unavailable.
	Held int
	// From is the previous model in the session, or empty.
	From string
}

// Warning is a guard notice shown to the user before a model selection takes effect.
type Warning struct {
	// Kind identifies the guard category.
	Kind string
	// Title is the confirmation prompt heading.
	Title string
	// Text explains the warning with relevant prices and token counts.
	Text string
	// Lasting allows the user to suppress future warnings by adding the model to Approved models.
	Lasting bool
	// Never blocks the model unconditionally via configuration.
	Never bool
	// Unasked refuses the pick in unattended runs, where nobody can be asked to confirm the warning.
	Unasked bool
}

// Guard evaluates a candidate model Pick and returns any applicable warnings.
type Guard interface {
	Guard(ctx context.Context, env *Env, pick Pick) []Warning
}

// guards returns registered Guard instances matching the route's kind or claimed host.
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

// Guarded contains the warnings and confirmation token for an evaluated Pick.
type Guarded struct {
	Pick     Pick
	Warnings []Warning
	// Token binds confirmations to a specific profile, pick, and warning set. Empty when no warnings apply.
	Token string
}

// Kinds returns the warning kinds in order.
func (g Guarded) Kinds() []string {
	kinds := make([]string, len(g.Warnings))
	for i, w := range g.Warnings {
		kinds[i] = w.Kind
	}
	return kinds
}

// Title returns a single warning's title or a generic heading when multiple apply.
func (g Guarded) Title() string {
	if len(g.Warnings) == 1 {
		return g.Warnings[0].Title
	}
	return "Model warnings"
}

// Text formats all warnings into a single display message.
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

// Confirmed reports whether token matches this Guarded confirmation token.
func (g Guarded) Confirmed(token string) bool {
	return token != "" && token == g.Token
}

// Lasting reports whether any warning can be permanently approved and none are blocked.
func (g Guarded) Lasting() bool {
	return slices.ContainsFunc(g.Warnings, func(w Warning) bool { return w.Lasting }) && len(g.Never()) == 0
}

// Never returns warnings that unconditionally forbid the model.
func (g Guarded) Never() []Warning {
	return slices.DeleteFunc(slices.Clone(g.Warnings), func(w Warning) bool { return !w.Never })
}

// Stopping returns warnings that block unattended runs.
func (g Guarded) Stopping() []Warning {
	return slices.DeleteFunc(slices.Clone(g.Warnings), func(w Warning) bool { return !w.Unasked || w.Never })
}

// Picked formats the selected model and provider for display.
func (g Guarded) Picked() string {
	if g.Pick.Route.Provider == "" {
		return g.Pick.Route.Model
	}
	return g.Pick.Route.Model + " on " + g.Pick.Route.Provider
}

// Refusal formats the explanation when a pick is blocked by configuration or an unattended run.
func (g Guarded) Refusal(warnings []Warning, unattended bool) string {
	var out strings.Builder
	switch {
	case len(Guarded{Warnings: warnings}.Never()) > 0:
		fmt.Fprintf(&out, "%s is blocked by Model safeguards in /settings.", g.Picked())
	case unattended:
		fmt.Fprintf(&out, "%s cannot be used unattended without approval. Select it interactively once and choose always allow, or adjust "+
			"Model safeguards in /settings.", g.Picked())
	default:
		fmt.Fprintf(&out, "%s is not used.", g.Picked())
	}
	for _, w := range warnings {
		out.WriteString("\n\n" + w.Title + ": " + w.Text)
	}
	return out.String()
}

// Guards runs all matching guards for pick, filtering out lasting warnings for approved models.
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

// Unattended checks whether a model configured for unattended use is blocked by Model safeguards.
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
	log.Warn().Str("provider", route.Provider).Str("model", route.Model).Strs("warnings", g.Kinds()).
		Msgf("An unattended run uses %s despite Model safeguards: %s", g.Picked(), g.Text())
	m.Answered(g, AnsweredOnce)
	return nil
}

// Warned runs all matching guards for pick without filtering out approved models.
func (m *Models) Warned(ctx context.Context, cfg *config.Config, pick Pick) []Warning {
	env := m.env(cfg, pick.Route, false)
	var warnings []Warning
	for _, guard := range m.guards(pick.Route) {
		warnings = append(warnings, guarding(ctx, guard, env, pick)...)
	}
	return warnings
}

// guarding invokes a single guard and recovers from panics.
func guarding(ctx context.Context, guard Guard, env *Env, pick Pick) (warnings []Warning) {
	defer func() {
		if p := recover(); p != nil {
			log.Warn().Msgf("A model guard failed on %s and was skipped: %v", pick.Route.Model, p)
			warnings = nil
		}
	}()
	return guard.Guard(ctx, env, pick)
}

// token computes a confirmation hash for the profile, route, previous model, and warning kinds.
func token(cfg *config.Config, pick Pick, kinds []string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{cfg.Profile(), pick.Route.Provider, pick.Route.Spec, pick.Route.Model,
		pick.Route.BaseURL, pick.From, strings.Join(kinds, ",")}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// Accepted reports whether the route's model is listed in Approved models.
func Accepted(cfg *config.Config, route provider.Route) bool {
	for _, item := range cfg.GetStringSlice(modelsconfig.GuardAccepted) {
		named, model := providerconfig.Split(item, func(id string) bool { return id == route.Provider })
		if strings.EqualFold(model, route.Model) && (named == "" || named == route.Provider) {
			return true
		}
	}
	return false
}

// Allow adds the pick's model to Approved models in config.
func (m *Models) Allow(cfg *config.Config, g Guarded) error {
	route := g.Pick.Route
	if route.Model == "" || Accepted(cfg, route) {
		return nil
	}
	kept := append(cfg.GetStringSlice(modelsconfig.GuardAccepted), providerconfig.Pair(route.Provider, route.Model))
	if err := cfg.Set(modelsconfig.GuardAccepted, kept); err != nil {
		return fmt.Errorf("Failed to save approval for %s: %w", g.Picked(), err)
	}
	return nil
}

// Confirmation responses counted by Answered.
const (
	// AnsweredOnce confirms the warning for this use only.
	AnsweredOnce = "once"
	// AnsweredAlways confirms and approves the model permanently.
	AnsweredAlways = "always"
	// AnsweredNo cancels the model selection.
	AnsweredNo = "no"
	// AnsweredRefused blocks the selection due to settings or unattended constraints.
	AnsweredRefused = "refused"
)

// Answered records a guard response in the process tallies.
func (m *Models) Answered(g Guarded, answer string) {
	m.tally.answer(g.Kinds(), answer)
}

// Tallies returns guard warning and response counts for this process.
func (m *Models) Tallies() (map[string]int, map[[2]string]int) {
	return m.tally.read()
}

// tally tracks guard warning and response counts.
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

// registerGuards registers guard settings and built-in guards.
func (m *Models) registerGuards(cfg *config.Config) {
	modelsconfig.Guards(cfg, providerconfig.PickModel)
	m.Register(ownGuards{})
}

// ownGuards implements the built-in expensive, deprecated, and switch guards.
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
	if w, ok := env.Host.training(ctx, env.Config, pick); ok {
		out = append(out, w)
	}
	if w, ok := env.Host.switched(ctx, env.Config, pick); ok {
		out = append(out, w)
	}
	return out
}

// expensive checks whether the model exceeds price limits using trusted provider or models.dev pricing.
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

// guardLimits returns the configured input and output price limits in USD per million tokens.
func guardLimits(cfg *config.Config) (input, output float64) {
	return cast.ToFloat64(cfg.Get(modelsconfig.GuardInput)), cast.ToFloat64(cfg.Get(modelsconfig.GuardOutput))
}

// overLimits returns a predicate matching unapproved models priced above Model safeguards limits.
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

// priceSource returns a human-readable label for a pricing source.
func priceSource(found pricing, spec provider.Spec) string {
	if found.source == FromDev {
		return "models.dev"
	}
	return spec.Label() + "'s model list"
}

// Costly returns a warning if a model's known input or output rate exceeds the given limits.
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
	fmt.Fprintf(&text, "%s costs %s per million input tokens and %s per million output tokens, exceeding the %s and %s limits in Model safeguards.", model,
		dollars(in), dollars(out), dollars(ratOf(input)), dollars(ratOf(output)))
	if price.Threshold > 0 && price.Above != nil {
		fmt.Fprintf(&text, " Requests over %s tokens cost %s and %s per million tokens.", strs.Thousands(price.Threshold),
			dollars(rat(price.Above.Input, true)), dollars(rat(price.Above.Output, true)))
	}
	if source != "" {
		fmt.Fprintf(&text, " Pricing source: %s.", source)
	}
	text.WriteString(" Confirm to use this model.")
	return Warning{Kind: Expensive, Title: "Expensive model", Text: text.String(), Lasting: true}, true
}

// rat parses a price string as an exact *big.Rat, returning nil if unknown or invalid.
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

// dollars formats a price as USD to two decimal places, or "an unknown price" when nil.
func dollars(r *big.Rat) string {
	if r == nil {
		return "an unknown price"
	}
	return "$" + fixed(r, 2)
}

// deprecated returns a warning if the route's model is marked deprecated.
func (m *Models) deprecated(ctx context.Context, cfg *config.Config, pick Pick) (Warning, bool) {
	if !cfg.GetBool(modelsconfig.GuardDeprecated) || pick.Route.Model == "" {
		return Warning{}, false
	}
	return Retiring(pick.Route.Model, m.Facts(ctx, cfg, pick.Route))
}

// Retiring returns a warning if facts mark the model as deprecated.
func Retiring(model string, facts provider.Facts) (Warning, bool) {
	model = strings.TrimSpace(model)
	if model == "" || !facts.Deprecated {
		return Warning{}, false
	}
	text := fmt.Sprintf("%s is marked as deprecated by its provider or models.dev and may be retired soon. Confirm to use this model.", model)
	return Warning{Kind: Deprecated, Title: "Deprecated model", Text: text, Lasting: true}, true
}

// training returns a warning if the route's provider listing says the vendor may train on what is sent to the model. It fires for any
// provider, relay or custom server whose listing carries the notice.
func (m *Models) training(ctx context.Context, cfg *config.Config, pick Pick) (Warning, bool) {
	if !cfg.GetBool(modelsconfig.GuardTraining) || pick.Route.Model == "" {
		return Warning{}, false
	}
	label := m.Spec(pick.Route).Label()
	if instance, ok := m.providers.Instance(cfg, pick.Route.Provider); ok {
		label = instance.Label()
	}
	w, ok := Trains(pick.Route.Model, label, m.Facts(ctx, cfg, pick.Route))
	// Unattended runs (schedules, subagents, mixtures, fallbacks with nobody present) refuse the model unless the setting allows it.
	w.Unasked = ok && !cfg.GetBool(modelsconfig.GuardTrainingUnattended)
	return w, ok
}

// Trains returns a warning if facts say the vendor may train on prompts and responses sent to model on the provider named label.
func Trains(model, label string, facts provider.Facts) (Warning, bool) {
	model = strings.TrimSpace(model)
	if model == "" || !facts.Trains {
		return Warning{}, false
	}
	source := "The provider's model list"
	if label = strings.TrimSpace(label); label != "" {
		source = label + "'s model list"
	}
	text := fmt.Sprintf("%s says prompts sent to %s and its responses may be used to train future models. Do not send confidential, "+
		"proprietary, personal, or other sensitive data to it. Confirm only if training on what you send is acceptable.", source, model)
	return Warning{Kind: Training, Title: "Data-training model", Text: text, Lasting: true}, true
}

// switched warns when switching models in a large session and estimates the uncached input cost.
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
		w.Text += fmt.Sprintf(" Above %s tokens, %s costs %s per million input tokens and %s per million output tokens.",
			strs.Thousands(price.Threshold), pick.Route.Model, dollars(rat(price.Above.Input, true)), dollars(rat(price.Above.Output, true)))
	}
	if per := rat(rate, true); per != nil {
		cost := new(big.Rat).Mul(big.NewRat(int64(pick.Held), 1_000_000), per)
		w.Text += fmt.Sprintf(" Re-reading the context costs approximately %s.", CostLabel(cost))
	}
	return w, true
}

// Switching warns when changing to a different model in a session at or above threshold tokens.
func Switching(held, threshold int, from, to string) (Warning, bool) {
	to, from = strings.TrimSpace(to), strings.TrimSpace(from)
	if held <= 0 || threshold <= 0 || held < threshold || to == "" || from != "" && to == from {
		return Warning{}, false
	}
	text := fmt.Sprintf("This session has about %s tokens. Switching to %s will re-process the full context without cache on the next reply, "+
		"incurring a one-time uncached input cost. Model switch threshold in /settings is %s. Set it to 0 to disable this warning.",
		strs.Thousands(held), to, strs.Thousands(threshold))
	return Warning{Kind: Switch, Title: "Large switch", Text: text}, true
}
