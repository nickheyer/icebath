package models

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Gone is a provider refusal saying it does not serve a model, kept so diagnostics can explain it while the model is still configured.
type Gone struct {
	// Said is the provider's refusal message.
	Said string    `json:"said"`
	At   time.Time `json:"at"`
}

// LearnGone records that the provider refused route.Model as a model it does not serve, with its message. A refusal that names other
// models the provider lists turns those into suggestions in Retired.
func (m *Models) LearnGone(cfg *config.Config, route provider.Route, said string) {
	said = strings.TrimSpace(said)
	m.learn(cfg, route, func(learned *learnedModel) { learned.Gone = &Gone{Said: said, At: time.Now()} })
}

// ForgetGone clears a recorded refusal once the provider serves route.Model again.
func (m *Models) ForgetGone(cfg *config.Config, route provider.Route) {
	if m.learnedAll(cfg)[listingKey(route)][route.Model].Gone == nil {
		return
	}
	m.learn(cfg, route, func(learned *learnedModel) { learned.Gone = nil })
}

// unrefused drops from a stand-in model list (one the provider did not answer itself) every model the provider refused as unknown within
// the model list cache duration, so a retired model is not offered again until the provider's own list names it.
func (m *Models) unrefused(cfg *config.Config, route provider.Route, rows []provider.Facts) []provider.Facts {
	learned := m.learnedAll(cfg)[listingKey(route)]
	if len(learned) == 0 {
		return rows
	}
	kept := cfg.GetDuration(modelsconfig.KeptFor)
	return slices.DeleteFunc(slices.Clone(rows), func(row provider.Facts) bool {
		gone := learned[row.ID].Gone
		return gone != nil && time.Since(gone.At) < kept
	})
}

// Retired is a configured model its provider no longer serves or marks as deprecated.
type Retired struct {
	Picked
	// Label is the provider's display title.
	Label string
	// Gone is true when requests to the model fail: the provider's current list leaves it out or the provider refused it as unknown.
	Gone bool
	// Text explains what happened and what to do.
	Text string
	// Suggestions are listed models closest to the configured one, best first.
	Suggestions []string
	// Named is true when the provider's own refusal names the suggestions, so its single suggestion is the replacement it states.
	Named bool
}

// quotedID matches a model ID quoted in a provider message with backticks or straight or curly quotes.
var quotedID = lazyRegexp("[`'\"‘“]([^`'\"’”\\s]{2,})[`'\"’”]")

// Retired returns every configured model whose provider no longer serves it or marks it as deprecated. The provider's own model list is
// the authority: a model counts as gone only when a list that the provider answered leaves it out, or when the provider refused a request
// to it as unknown within the model list cache duration. Lists that a provider cannot be asked for, servers you run yourself that may
// expose unlisted models, and programs that pick their own model are not judged. With refresh, every provider is asked again.
func (m *Models) Retired(ctx context.Context, cfg *config.Config, refresh bool) []Retired {
	var out []Retired
	kept := cfg.GetDuration(modelsconfig.KeptFor)
	for _, picked := range m.Picked(cfg) {
		route := picked.Route
		instance, ok := m.providers.Instance(cfg, route.Provider)
		if !ok || instance.Disabled || route.Model == "" || strings.Contains(route.Model, "${") {
			continue
		}
		spec := m.Spec(route)
		if instance.Own || route.Local || spec.Local || spec.Mode == provider.ModeACP || route.Mode == provider.ModeACP {
			continue
		}
		label := instance.Label()
		catalog := m.Catalog(ctx, cfg, route, refresh)
		ids := catalog.IDs
		listed := !catalog.StandIn && catalog.Unlisted == nil && !catalog.Stale && len(ids) > 0
		_, _, found := m.lookup(cfg, route, ids, route.Model)
		gone := m.learnedAll(cfg)[listingKey(route)][route.Model].Gone
		if gone != nil && time.Since(gone.At) >= kept {
			gone = nil
		}
		retired := Retired{Picked: picked, Label: label}
		switch {
		case listed && !found:
			retired.Gone = true
			retired.Text = fmt.Sprintf("%s no longer lists %s, which %s uses, so requests to it fail. Choose another model for %s in /settings.",
				label, route.Model, picked.Where, picked.Where)
			retired.Suggestions = closest(route.Model, ids)
		case gone != nil:
			retired.Gone = true
			retired.Text = fmt.Sprintf("%s refused %s, which %s uses, as a model it does not serve on %s. Choose another model for %s in "+
				"/settings.", label, route.Model, picked.Where, gone.At.Local().Format("January 2, 2006"), picked.Where)
			if said := strs.Sentence(gone.Said); said != "" {
				retired.Text += " " + label + " said: " + said
			}
			retired.Suggestions = named(gone.Said, route.Model, ids)
			retired.Named = len(retired.Suggestions) > 0
			if len(retired.Suggestions) == 0 {
				retired.Suggestions = closest(route.Model, ids)
			}
		case found:
			row, _ := catalog.Row(route.Model)
			if !row.Facts.Deprecated {
				continue
			}
			retired.Text = fmt.Sprintf("%s marks %s, which %s uses, as deprecated, so it may stop working. Choose another model for %s in "+
				"/settings before it is retired.", label, route.Model, picked.Where, picked.Where)
			retired.Suggestions = slices.DeleteFunc(closest(route.Model, ids), func(id string) bool {
				other, _ := catalog.Row(id)
				return other.Facts.Deprecated || strings.EqualFold(id, route.Model)
			})
		default:
			continue
		}
		if len(retired.Suggestions) > 0 {
			retired.Text += " Listed models close to it: " + strs.And(retired.Suggestions) + "."
		}
		out = append(out, retired)
	}
	return out
}

// telling is the startup check for configured models their provider no longer serves: what Telling hands over and the run Start begins.
type telling struct {
	mu   sync.Mutex
	ctx  context.Context
	cfg  *config.Config
	tell func(profile, text string)
	// cancel ends the running check, or is nil before Start began one
	cancel context.CancelFunc
	// done is set once Start began the check or Close ran, so the check runs at most once and never after Close
	done bool
	wg   sync.WaitGroup
}

// Telling hands over where the startup check tells: through tell, for cfg's profile, under ctx. It starts nothing, Start does.
func (m *Models) Telling(ctx context.Context, cfg *config.Config, tell func(profile, text string)) {
	m.told.mu.Lock()
	defer m.told.mu.Unlock()
	m.told.ctx, m.told.cfg, m.told.tell = ctx, cfg, tell
}

// Start queues one startup notice through the tell Telling handed over for each model of the profile that its provider no longer
// serves or marks as deprecated. The check runs once in the background and judges from cached model lists and recorded refusals only, so
// startup never waits on a provider and the notice still appears when the configured model can no longer answer. Later calls, calls
// after Close and calls before Telling start nothing. Close ends the check and waits for it.
func (m *Models) Start() {
	t := &m.told
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done || t.tell == nil {
		return
	}
	t.done = true
	ctx, cancel := context.WithCancel(t.ctx)
	t.cancel = cancel
	cfg, tell := t.cfg, t.tell
	t.wg.Go(func() {
		defer cancel()
		m.tellRetired(ctx, cfg, tell)
	})
}

// Close ends the startup check and waits for it to return.
func (m *Models) Close() error {
	t := &m.told
	t.mu.Lock()
	t.done = true
	cancel := t.cancel
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	t.wg.Wait()
	return nil
}

// tellRetired tells, through tell, each configured model of cfg's profile that Retired judges from cached lists, until ctx ends. A
// profile with no model a provider list can judge reads no model cache.
func (m *Models) tellRetired(ctx context.Context, cfg *config.Config, tell func(profile, text string)) {
	defer func() {
		if p := recover(); p != nil {
			log.Warn().Msgf("Checking configured models for retirement failed: %v", p)
		}
	}()
	for _, retired := range m.Retired(Offline(ctx), cfg, false) {
		if ctx.Err() != nil {
			return
		}
		tell(cfg.Profile(), "⚠ "+retired.Text+" Run /doctor for details.")
	}
}

// MoveTo changes the setting at key that holds model to the model to on the same provider, once the provider's model list accepts it,
// and returns a sentence saying what changed. A list keeps its other entries.
func (m *Models) MoveTo(ctx context.Context, cfg *config.Config, key, model, to string) (string, error) {
	if to = strings.TrimSpace(to); to == "" {
		return "", errors.New("Name the model to use instead.")
	}
	for _, picked := range m.Picked(cfg) {
		if picked.Key != key || !strings.EqualFold(picked.Route.Model, strings.TrimSpace(model)) {
			continue
		}
		route := picked.Route
		route.Model = to
		verdict := m.Validate(ctx, cfg, route)
		if !verdict.Accepted {
			return "", errors.New(verdict.Message)
		}
		if err := m.Move(cfg, picked, verdict.Model); err != nil {
			return "", err
		}
		return "Changed " + picked.Where + " from " + picked.Route.Model + " to " + verdict.Model + ".", nil
	}
	return "", fmt.Errorf("No setting %s holds the model %s. Check the setting in /settings.", key, model)
}

// closest returns up to three listed IDs most similar to model, best first.
func closest(model string, ids []string) []string {
	byLower := make(map[string]string, len(ids))
	pool := make([]string, 0, len(ids))
	for _, id := range ids {
		lower := strings.ToLower(id)
		if _, seen := byLower[lower]; !seen {
			pool = append(pool, lower)
		}
		byLower[lower] = id
	}
	var out []string
	for _, lower := range diff.Close(strings.ToLower(model), pool, 3, 0.5) {
		out = append(out, byLower[lower])
	}
	return out
}

// named returns the listed IDs a provider message quotes, other than model itself, in the order it names them.
func named(said, model string, ids []string) []string {
	var out []string
	for _, match := range quotedID().FindAllStringSubmatch(said, -1) {
		candidate := strings.Trim(match[1], ".,;:")
		at := slices.IndexFunc(ids, func(id string) bool { return strings.EqualFold(id, candidate) })
		if at < 0 || strings.EqualFold(ids[at], model) || slices.Contains(out, ids[at]) {
			continue
		}
		out = append(out, ids[at])
	}
	return out
}
