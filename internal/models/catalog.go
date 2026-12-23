package models

import (
	"context"
	"math/big"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Catalog lists chat models offered by a provider route in provider order with picker details.
type Catalog struct {
	// IDs contains each row's ID in row order.
	IDs  []string
	Rows []CatalogRow
	// StandIn is true when the provider could not be queried and rows fall back to models.dev for the route kind.
	StandIn bool
	// Stale is true when rows come from an expired or fallback cached listing. Gated models are omitted unless freshly confirmed.
	Stale bool
	// Unlisted explains why the provider did not return a model list, or nil when a non-empty list is available.
	Unlisted *Unlisted
}

// CatalogRow pairs a catalog model's cached facts with a short picker note such as default, free, or deprecated.
type CatalogRow struct {
	Facts provider.Facts
	Note  string
}

// Row returns the catalog row matching id, preferring an exact match before a case-insensitive match.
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

// Catalog returns visible chat models for the route in provider order, falling back to models.dev when the provider cannot be queried.
// If refresh is true, the provider is queried immediately. Unlisted is set when no catalog rows are available.
func (m *Models) Catalog(ctx context.Context, cfg *config.Config, route provider.Route, refresh bool) Catalog {
	read := m.listing(ctx, cfg, route, refresh)
	if read.ok {
		rows := read.rows
		if read.stale {
			rows = confirmed(rows)
		}
		rows = curate(rows, m.curatedFor(ctx, cfg, route, !IsOffline(ctx), refresh), false)
		catalog := m.catalogOf(ctx, cfg, route, rows)
		catalog.Stale = read.stale
		// Preserve the unlisted reason when a server returns no models or discovery is off without configured models.
		if len(catalog.Rows) == 0 {
			catalog.Unlisted = read.unlisted
		}
		return catalog
	}
	unlisted := read.unlisted
	if unlisted == nil || unlisted.URL == "" && unlisted.Err == nil && unlisted.Status == 0 && !unlisted.Shape {
		unlisted = &Unlisted{None: true}
	}
	stand := m.unrefused(cfg, route, curate(m.Registered(cfg, route, !IsOffline(ctx)), m.curatedFor(ctx, cfg, route, !IsOffline(ctx), refresh), true))
	catalog := m.catalogOf(ctx, cfg, route, stand)
	catalog.StandIn, catalog.Unlisted = len(catalog.Rows) > 0, unlisted
	return catalog
}

// confirmed drops gated models from an unconfirmed cached listing.
func confirmed(rows []provider.Facts) []provider.Facts {
	return slices.DeleteFunc(slices.Clone(rows), func(row provider.Facts) bool { return row.Gated })
}

// catalogOf builds a Catalog from visible chat rows, enriched with merged facts and picker notes.
func (m *Models) catalogOf(ctx context.Context, cfg *config.Config, route provider.Route, rows []provider.Facts) Catalog {
	var catalog Catalog
	for _, row := range rows {
		if row.Hidden {
			continue
		}
		facts := m.merged(ctx, cfg, route, &row, false)
		if !chats(row, facts) {
			continue
		}
		catalog.IDs = append(catalog.IDs, facts.ID)
		catalog.Rows = append(catalog.Rows, CatalogRow{Facts: facts, Note: noteOf(facts)})
	}
	return catalog
}

// chats reports whether a listed model produces text output, using row metadata first and merged facts as a fallback.
func chats(row, facts provider.Facts) bool {
	if row.Kind != "" || len(row.Outputs) > 0 {
		return row.Chat()
	}
	return facts.Chat()
}

// noteOf builds the comma-separated picker note for a model (default, free, deprecated, trains on prompts, no tools).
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
	if facts.Trains {
		notes = append(notes, "trains on prompts")
	}
	if facts.Tools == provider.No {
		notes = append(notes, "no tools")
	}
	return strings.Join(notes, ", ")
}

// Free reports whether price has at least one stated rate and all stated rates are zero.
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

// total returns the sum of per-million input and output rates, or false if neither is set.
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

// candidates returns merged facts for the route's listed models, falling back to models.dev if no listing is available.
func (m *Models) candidates(ctx context.Context, cfg *config.Config, route provider.Route) []provider.Facts {
	rows, ok := m.Listing(ctx, cfg, route, false)
	if !ok {
		rows = m.Registered(cfg, route, !IsOffline(ctx))
	}
	return m.filled(ctx, cfg, route, curate(rows, m.curatedFor(ctx, cfg, route, !IsOffline(ctx), false), !ok))
}

// filled enriches each listing row with locally merged facts without probing servers.
func (m *Models) filled(ctx context.Context, cfg *config.Config, route provider.Route, rows []provider.Facts) []provider.Facts {
	out := make([]provider.Facts, 0, len(rows))
	for _, row := range rows {
		out = append(out, m.merged(ctx, cfg, route, &row, false))
	}
	return out
}

// pickDefault selects a default chat model from rows, honoring picked models, explicit defaults, tool support, cost limits, rank, and release date.
func pickDefault(rows []provider.Facts, picked []string, costly func(provider.Facts) bool) string {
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
	toolless := func(row provider.Facts) bool { return row.Tools == provider.No }
	pool := usable
	for _, flagged := range []func(provider.Facts) bool{
		func(row provider.Facts) bool { return toolless(row) || costly != nil && costly(row) },
		toolless,
	} {
		if kept := slices.DeleteFunc(slices.Clone(usable), flagged); len(kept) > 0 {
			pool = kept
			break
		}
	}
	current := slices.DeleteFunc(slices.Clone(pool), func(row provider.Facts) bool { return row.Deprecated })
	best := -1
	for i, row := range current {
		if row.Rank > 0 && (best < 0 || row.Rank < current[best].Rank) {
			best = i
		}
	}
	if best >= 0 {
		return current[best].ID
	}
	for i, row := range current {
		if row.Tools == provider.Yes && !row.Released.IsZero() && (best < 0 || row.Released.After(current[best].Released)) {
			best = i
		}
	}
	if best >= 0 {
		return current[best].ID
	}
	if len(pool) > 0 {
		return pool[0].ID
	}
	return ""
}

// DefaultModel returns the provider's configured default model, or selects a model from cached listings or models.dev without network calls.
func (m *Models) DefaultModel(cfg *config.Config, instance provider.Instance) string {
	if set := strings.TrimSpace(instance.Model.Read); set != "" || m == nil {
		return set
	}
	route := instanceRoute(instance)
	rows, ok := m.keptForInstance(cfg, instance)
	if !ok {
		rows = m.Registered(cfg, route, false)
	}
	// The catalog's labeled default is read from cache only, so picking a default never waits on the network.
	rows = curate(rows, m.curatedFor(context.Background(), cfg, route, false, false), !ok)
	return pickDefault(m.filled(context.Background(), cfg, route, rows), instance.Models, overLimits(cfg, route))
}

// RouteDefault returns the configured default model for route, or selects a model from candidates (fetching the listing if uncached).
func (m *Models) RouteDefault(ctx context.Context, cfg *config.Config, route provider.Route) string {
	instance, known := m.providers.Instance(cfg, route.Provider)
	if known {
		if set := strings.TrimSpace(instance.Model.Read); set != "" {
			return set
		}
	}
	return pickDefault(m.candidates(ctx, cfg, route), instance.Models, overLimits(cfg, route))
}

// cheapest returns the row passing test with the lowest combined input and output token price.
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

// HelperModel returns set if non-empty, otherwise the cheapest non-deprecated tool-calling chat model with at least MinimumContext tokens, or route.Model.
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

// VisionModel returns route.Model if it accepts images, otherwise the cheapest (or first) non-deprecated image-capable chat model.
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

// OfKind returns visible candidate models matching kind in provider order.
func (m *Models) OfKind(ctx context.Context, cfg *config.Config, route provider.Route, kind string) []provider.Facts {
	return slices.DeleteFunc(m.candidates(ctx, cfg, route), func(row provider.Facts) bool {
		return row.Hidden || !strings.EqualFold(row.Kind, kind)
	})
}
