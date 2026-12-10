package models

import (
	"cmp"
	"context"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The labels Marker gives a window.
const (
	// MarkerPinned labels a window that a setting of the profile's overrides states
	MarkerPinned = "pinned"
	// MarkerFallback labels DefaultContext standing in for a window that no source states
	MarkerFallback = "fallback"
)

// windowPins is what the profile's overrides state about the window of a route's model: the window of the model's own entry, of the entry
// for every model of its provider and of the entry for every provider, and whether the provider's entries mention the model, which keeps
// the entry for every provider out
type windowPins struct {
	own, every, all int
	mentioned       bool
}

// pins returns what the profile's overrides state about the window of the route's model.
func (m *Models) pins(cfg *config.Config, route provider.Route) windowPins {
	explicit, every := m.explicit(cfg, route), m.every(cfg, route)
	var pins windowPins
	pins.own, _ = m.overrideInt(cfg, explicit, modelsconfig.OverrideContext)
	pins.every, _ = m.overrideInt(cfg, every, modelsconfig.OverrideContext)
	pins.all, _ = m.overrideInt(cfg, m.fallback(cfg), modelsconfig.OverrideContext)
	pins.mentioned = explicit != nil || every != nil
	return pins
}

// Marker labels the window that ContextLength gives for the route: MarkerPinned when a setting of the profile's overrides states it,
// MarkerFallback when no source states a window and DefaultContext stands in, and empty when a source states it.
func (m *Models) Marker(ctx context.Context, cfg *config.Config, route provider.Route) string {
	window, assumed := m.Window(ctx, cfg, route)
	return m.label(ctx, cfg, route, window, window, assumed)
}

// MarkerOf labels a window found for the route earlier, such as the window a session's context engine runs on, as Marker labels the
// route's window: MarkerPinned when a setting states it, MarkerFallback when it is DefaultContext standing in, either because the route's
// window is still assumed or because no source and no setting gives it any more, and empty otherwise. It is empty for no window.
func (m *Models) MarkerOf(ctx context.Context, cfg *config.Config, route provider.Route, window int) string {
	if window <= 0 {
		return ""
	}
	current, assumed := m.Window(ctx, cfg, route)
	return m.label(ctx, cfg, route, window, current, assumed)
}

// label labels the window shown for the route, given the window the route has now and whether that one was assumed.
func (m *Models) label(ctx context.Context, cfg *config.Config, route provider.Route, shown, current int, assumed bool) string {
	if pin, ok := m.pin(ctx, cfg, route); ok && pin == shown {
		return MarkerPinned
	}
	if shown == current && assumed || shown != current && shown == DefaultContext {
		return MarkerFallback
	}
	return ""
}

// Advertised returns the window that the sources other than the profile's overrides state for the route's model, read only from what this
// computer keeps: the provider's listing, the window a refusal of the provider taught, the models.dev registry and a server on this
// machine, as Facts orders them. No server is asked. It is 0 when no source states a window.
func (m *Models) Advertised(ctx context.Context, cfg *config.Config, route provider.Route) int {
	if strings.TrimSpace(route.Model) == "" {
		return 0
	}
	facts, _ := m.stated(ctx, cfg, route)
	return facts.Window
}

// pin returns the window a setting of the profile's overrides states for the route's model: its own entry's, then the window of the entry
// for every model of its provider, then the window of the entry for every provider when no source names the model and the provider's
// entries do not mention it. ok is false when no setting states the model's window.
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

// stated returns the route model's facts as Facts finds them without the profile's overrides, each source read from what this computer
// keeps. known is false when no listing, registry or server names the model, which is when the entry for every provider fills in.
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

// warnPin warns once for each provider, model and window set when the window a setting of the profile's overrides states for the route's
// model differs from the window its provider states. The setting still wins.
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
			Msgf("The context window is set to %s tokens for %s, but its provider states %s. The setting wins. Clear Context window under "+
				"model limits in /providers to use the provider's window", strs.Thousands(pin), route.Model, strs.Thousands(advertised))
	}
}
