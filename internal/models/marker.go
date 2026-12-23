package models

import (
	"cmp"
	"context"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Window source markers returned by Marker and MarkerOf.
const (
	// MarkerPinned marks a context window set by configuration overrides.
	MarkerPinned = "pinned"
	// MarkerFallback marks a DefaultContext fallback when no source specifies a window.
	MarkerFallback = "fallback"
)

// windowPins records override context windows at model, provider, and global levels.
type windowPins struct {
	own, every, all int
	mentioned       bool
}

// pins extracts active context window overrides for the route.
func (m *Models) pins(cfg *config.Config, route provider.Route) windowPins {
	explicit, every := m.explicit(cfg, route), m.every(cfg, route)
	var pins windowPins
	pins.own, _ = m.overrideInt(cfg, explicit, modelsconfig.OverrideContext)
	pins.every, _ = m.overrideInt(cfg, every, modelsconfig.OverrideContext)
	pins.all, _ = m.overrideInt(cfg, m.fallback(cfg), modelsconfig.OverrideContext)
	pins.mentioned = explicit != nil || every != nil
	return pins
}

// Marker returns MarkerPinned, MarkerFallback, or "" describing the source of the route's context window.
func (m *Models) Marker(ctx context.Context, cfg *config.Config, route provider.Route) string {
	window, assumed := m.Window(ctx, cfg, route)
	return m.label(ctx, cfg, route, window, window, assumed)
}

// MarkerOf returns MarkerPinned, MarkerFallback, or "" for a previously resolved window.
func (m *Models) MarkerOf(ctx context.Context, cfg *config.Config, route provider.Route, window int) string {
	if window <= 0 {
		return ""
	}
	current, assumed := m.Window(ctx, cfg, route)
	return m.label(ctx, cfg, route, window, current, assumed)
}

// label classifies shown relative to current and assumed.
func (m *Models) label(ctx context.Context, cfg *config.Config, route provider.Route, shown, current int, assumed bool) string {
	if pin, ok := m.pin(ctx, cfg, route); ok && pin == shown {
		return MarkerPinned
	}
	if shown == current && assumed || shown != current && shown == DefaultContext {
		return MarkerFallback
	}
	return ""
}

// Advertised returns the context window stated by non-override sources without making network requests.
func (m *Models) Advertised(ctx context.Context, cfg *config.Config, route provider.Route) int {
	if strings.TrimSpace(route.Model) == "" {
		return 0
	}
	facts, _ := m.stated(ctx, cfg, route)
	return facts.Window
}

// pin returns the effective override context window for route, or false if none applies.
func (m *Models) pin(ctx context.Context, cfg *config.Config, route provider.Route) (int, bool) {
	if strings.TrimSpace(route.Model) == "" {
		return 0, false
	}
	pins := m.pins(cfg, route)
	if n := cmp.Or(pins.own, pins.every); n > 0 {
		return n, true
	}
	if pins.mentioned || pins.all <= 0 {
		return 0, false
	}
	if _, known := m.stated(ctx, cfg, route); known {
		return 0, false
	}
	return pins.all, true
}

// stated gathers offline model facts from non-override sources; known is true if any listing, registry, or probe matched.
func (m *Models) stated(ctx context.Context, cfg *config.Config, route provider.Route) (provider.Facts, bool) {
	ctx = Offline(ctx)
	var facts provider.Facts
	known := false
	if rows, ok := m.Listing(ctx, cfg, route, false); ok {
		if row, ok := Find(rows, route.Model); ok {
			route.Model = row.ID
			facts.Fill(row)
			known = true
		}
	}
	learned := m.Learned(cfg, route)
	facts.Fill(learned)
	if registered, ok := m.devFacts(cfg, route, route.Model); ok {
		facts.Fill(registered)
		known = true
	}
	if facts.Canonical != "" && !strings.EqualFold(facts.Canonical, route.Model) {
		if registered, ok := m.devFacts(cfg, route, facts.Canonical); ok {
			facts.Fill(registered)
			known = true
		}
	}
	if strings.TrimSpace(facts.Vendor) == "" {
		facts.Vendor = cmp.Or(m.maker(cfg, route.Model), m.maker(cfg, facts.Canonical))
	}
	if served, ok := m.Served(ctx, cfg, route); ok {
		facts.Fill(served)
		known = true
	}
	if adjust := m.Spec(route).Adjust; adjust != nil {
		adjust(route, cfg.View(providerconfig.Key).View(route.Provider), &facts)
	}
	if learned.Window > 0 && (facts.Window == 0 || learned.Window < facts.Window) {
		facts.Window = learned.Window
	}
	return facts, known
}

// warnPin logs a one-time warning when a configured context window override differs from the provider's advertised window.
func (m *Models) warnPin(cfg *config.Config, route provider.Route, pin, advertised int) {
	if pin <= 0 || advertised <= 0 || advertised == pin {
		return
	}
	s := m.of(cfg)
	key := "pin:" + strings.ToLower(route.Provider) + "\x00" + route.Model + "\x00" + strconv.Itoa(pin)
	s.mu.Lock()
	seen := s.warned[key]
	s.warned[key] = true
	s.mu.Unlock()
	if !seen {
		log.Warn().Str("model", route.Model).Str("provider", route.Provider).
			Msgf("Context window is overridden to %s tokens for %s, while the provider advertises %s. Run /providers limits %s %s "+
				"context_window=auto to use the provider's value.", strs.Thousands(pin), route.Model, strs.Thousands(advertised), route.Provider,
				route.Model)
	}
}
