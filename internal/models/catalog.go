package models

import (
	"context"
	"math/big"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Catalog lists the chat models a route's provider offers, in the provider's own order, with the picker's details for each model.
type Catalog struct {
	// IDs has every row's id, in the rows' order.
	IDs  []string
	Rows []CatalogRow
	// StandIn is true when the provider could not be asked, and the rows are the models.dev registry's models for the route's kind.
	StandIn bool
	// Unlisted is the reason the provider did not give its own list. It is nil when the provider gave a list now or earlier.
	Unlisted *Unlisted
}

// CatalogRow is one model in a catalog: every fact known without asking the provider again, and a short note that sets the model apart,
// such as free, the provider's default, or deprecated.
type CatalogRow struct {
	Facts provider.Facts
	Note  string
}

// Row returns the catalog row with the id, matched exactly and then regardless of case.
func (c Catalog) Row(id string) (CatalogRow, bool) {
	for _, exact := range []bool{true, false} {
		for _, row := range c.Rows {
			if exact && row.Facts.ID == id || !exact && strings.EqualFold(row.Facts.ID, id) {
				return row, true
			}
		}
	}
	return CatalogRow{}, false
}

// Catalog returns the route provider's chat models: the listing rows that answer in text and are not hidden, in the provider's order.
// When the provider can't be asked, the rows are the models.dev registry's chat models for the route's kind, marked as a stand-in. When
// the kind has no models.dev id either, the catalog is empty and Unlisted gives the reason. refresh reads the provider now.
func (m *Models) Catalog(ctx context.Context, cfg *config.Config, route provider.Route, refresh bool) Catalog {
	read := m.listing(ctx, cfg, route, refresh)
	if read.ok {
		return m.catalogOf(ctx, cfg, route, read.rows)
	}
	unlisted := read.unlisted
	if unlisted == nil || unlisted.URL == "" && unlisted.Err == nil && unlisted.Status == 0 && !unlisted.Shape {
		unlisted = &Unlisted{None: true}
	}
	catalog := m.catalogOf(ctx, cfg, route, m.Registered(cfg, route, true))
	catalog.StandIn, catalog.Unlisted = len(catalog.Rows) > 0, unlisted
	return catalog
}

// catalogOf returns a catalog with the rows that answer in text and are not hidden, each row with every known fact.
func (m *Models) catalogOf(ctx context.Context, cfg *config.Config, route provider.Route, rows []provider.Facts) Catalog {
	var catalog Catalog
	for _, row := range rows {
		if !row.Chat() || row.Hidden {
			continue
		}
		facts := m.merged(ctx, cfg, route, &row, false)
		catalog.IDs = append(catalog.IDs, facts.ID)
		catalog.Rows = append(catalog.Rows, CatalogRow{Facts: facts, Note: noteOf(facts)})
	}
	return catalog
}

// noteOf returns what sets a model apart in a picker: the provider's default, free, deprecated.
func noteOf(facts provider.Facts) string {
	var notes []string
	if facts.Default {
		notes = append(notes, "default")
	}
	if Free(facts.Price) {
		notes = append(notes, "free")
	}
	if facts.Deprecated {
		notes = append(notes, "deprecated")
	}
	return strings.Join(notes, ", ")
}

// Free reports whether a price is stated and every rate it states is zero.
func Free(price *provider.Price) bool {
	if price == nil {
		return false
	}
	stated := false
	for _, rate := range []string{price.Input, price.Output, price.Request} {
		if strings.TrimSpace(rate) == "" {
			continue
		}
		value, ok := new(big.Rat).SetString(strings.TrimSpace(rate))
		if !ok || value.Sign() != 0 {
			return false
		}
		stated = true
	}
	return stated
}

// total returns the cost of a million tokens read and a million written at the price. ok is false when the price states neither.
func total(price *provider.Price) (*big.Rat, bool) {
	if price == nil {
		return nil, false
	}
	sum, stated := new(big.Rat), false
	for _, rate := range []string{price.Input, price.Output} {
		if value, ok := new(big.Rat).SetString(strings.TrimSpace(rate)); ok && strings.TrimSpace(rate) != "" {
			sum.Add(sum, value)
			stated = true
		}
	}
	return sum, stated
}

// candidates returns the route provider's models with every known fact: its listing, read when no listing is cached, otherwise the
// models.dev registry's models for its kind.
func (m *Models) candidates(ctx context.Context, cfg *config.Config, route provider.Route) []provider.Facts {
	rows, ok := m.Listing(ctx, cfg, route, false)
	if !ok {
		rows = m.Registered(cfg, route, true)
	}
	return m.filled(ctx, cfg, route, rows)
}

// filled returns the rows, each with every fact known without asking a server again.
func (m *Models) filled(ctx context.Context, cfg *config.Config, route provider.Route, rows []provider.Facts) []provider.Facts {
	out := make([]provider.Facts, 0, len(rows))
	for _, row := range rows {
		out = append(out, m.merged(ctx, cfg, route, &row, false))
	}
	return out
}

// pickDefault returns the default model among a provider's rows: a row the listing marks as its default, then the row the provider ranks
// first among rows not hidden or deprecated, then the newest released chat row that calls tools, then the first chat row. When the user
// picked models for the provider, only the picked models count, and the first picked model is the default when the listing lacks all of
// them. It is empty when there is no chat row.
func pickDefault(rows []provider.Facts, picked []string) string {
	usable := slices.DeleteFunc(slices.Clone(rows), func(row provider.Facts) bool { return !row.Chat() || row.Hidden })
	if len(picked) > 0 {
		chosen := slices.DeleteFunc(slices.Clone(usable), func(row provider.Facts) bool {
			return !slices.ContainsFunc(picked, func(id string) bool { return strings.EqualFold(id, row.ID) })
		})
		if len(chosen) == 0 {
			return strings.TrimSpace(picked[0])
		}
		usable = chosen
	}
	for _, row := range usable {
		if row.Default {
			return row.ID
		}
	}
	current := slices.DeleteFunc(slices.Clone(usable), func(row provider.Facts) bool { return row.Deprecated })
	best := -1
	for i, row := range current {
		if row.Rank > 0 && (best < 0 || row.Rank < current[best].Rank) {
			best = i
		}
	}
	if best >= 0 {
		return current[best].ID
	}
	for _, generalOnly := range []bool{true, false} {
		for i, row := range current {
			if generalOnly && specializedChat(row.ID) {
				continue
			}
			if row.Tools == provider.Yes && !row.Released.IsZero() && (best < 0 || row.Released.After(current[best].Released)) {
				best = i
			}
		}
		if best >= 0 {
			return current[best].ID
		}
	}
	for _, row := range usable {
		if !specializedChat(row.ID) {
			return row.ID
		}
	}
	if len(usable) > 0 {
		return usable[0].ID
	}
	return ""
}

// specializedChat reports whether id names a domain-specific or single-modality variant that should not win default fallback over general chat models.
func specializedChat(id string) bool {
	tokens := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(id)), func(r rune) bool {
		return r == '-' || r == '_' || r == '/'
	})
	for i, token := range tokens {
		switch token {
		case "healthcare", "medical", "audio", "realtime", "search", "moderation", "safeguard", "transcribe", "tts":
			return true
		case "deep":
			if i+1 < len(tokens) && tokens[i+1] == "research" {
				return true
			}
		}
	}
	return false
}

// DefaultModel returns the provider's default model, the rule every screen and every route follows: the provider's default model
// setting, otherwise the model the selection rules pick from its newest cached listing, otherwise from the models.dev registry's models
// for its kind. Nothing is fetched, so it is empty for a provider that was never listed and that models.dev does not describe.
// RouteDefault reads the listing when no listing is cached.
func (m *Models) DefaultModel(cfg *config.Config, instance provider.Instance) string {
	if set := strings.TrimSpace(instance.Model.Read); set != "" || m == nil {
		return set
	}
	route := provider.Route{Provider: instance.ID, Spec: instance.Spec.Name, BaseURL: instance.Spec.BaseURL, Mode: instance.Spec.Mode}
	rows, ok := m.keptForInstance(cfg, instance)
	if !ok {
		rows = m.Registered(cfg, route, false)
	}
	return pickDefault(m.filled(context.Background(), cfg, route, rows), instance.Models)
}

// RouteDefault returns the route provider's default model by the DefaultModel rules, and reads the route's listing when no listing is
// cached.
func (m *Models) RouteDefault(ctx context.Context, cfg *config.Config, route provider.Route) string {
	instance, known := m.providers.Instance(cfg, route.Provider)
	if known {
		if set := strings.TrimSpace(instance.Model.Read); set != "" {
			return set
		}
	}
	return pickDefault(m.candidates(ctx, cfg, route), instance.Models)
}

// cheapest returns the row with the lowest price for a million tokens read and a million written among the rows that pass the test. ok is
// false when no priced row passes the test.
func cheapest(rows []provider.Facts, test func(provider.Facts) bool) (provider.Facts, bool) {
	var best provider.Facts
	var lowest *big.Rat
	for _, row := range rows {
		if !test(row) {
			continue
		}
		if cost, ok := total(row.Price); ok && (lowest == nil || cost.Cmp(lowest) < 0) {
			best, lowest = row, cost
		}
	}
	return best, lowest != nil
}

// HelperModel returns the side jobs' model at the route's provider: the model in the job's setting, otherwise the cheapest priced chat
// model that calls tools and accepts at least MinimumContext tokens, otherwise the route's own model, which is the session's main model
// when the side job runs on the session's provider. It is empty when no such model is known.
func (m *Models) HelperModel(ctx context.Context, cfg *config.Config, route provider.Route, set string) string {
	if set = strings.TrimSpace(set); set != "" {
		return set
	}
	if row, ok := cheapest(m.candidates(ctx, cfg, route), func(row provider.Facts) bool {
		return row.Chat() && !row.Hidden && !row.Deprecated && row.Tools == provider.Yes && row.Window >= MinimumContext
	}); ok {
		return row.ID
	}
	return route.Model
}

// VisionModel returns the image side jobs' model at the route's provider: the route's own model when it accepts images, otherwise the
// cheapest listed chat model that accepts images, otherwise the first such model listed. ok is false when no model on the provider is
// known to accept images.
func (m *Models) VisionModel(ctx context.Context, cfg *config.Config, route provider.Route) (string, bool) {
	if route.Model != "" && m.Facts(ctx, cfg, route).Takes("image") {
		return route.Model, true
	}
	sees := func(row provider.Facts) bool {
		return row.Chat() && !row.Hidden && !row.Deprecated && row.Takes("image")
	}
	rows := m.candidates(ctx, cfg, route)
	if row, ok := cheapest(rows, sees); ok {
		return row.ID, true
	}
	if i := slices.IndexFunc(rows, sees); i >= 0 {
		return rows[i].ID, true
	}
	return "", false
}

// OfKind returns the route provider's models of one kind, such as speech, transcription, image or embedding, with every known fact, in
// the provider's order. Without a listing they are the models.dev registry's models of that kind.
func (m *Models) OfKind(ctx context.Context, cfg *config.Config, route provider.Route, kind string) []provider.Facts {
	return slices.DeleteFunc(m.candidates(ctx, cfg, route), func(row provider.Facts) bool {
		return row.Hidden || !strings.EqualFold(row.Kind, kind)
	})
}
