package models

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// DefaultContext is the fallback context window size when no source specifies one.
	DefaultContext = 256_000
	// MinimumContext is the minimum context window required by sessions, model switches, and helper jobs.
	MinimumContext = 64_000
)

// windowTTL is how long a resolved context window stays cached.
const windowTTL = 5 * time.Minute

// windowsKept caps the in-memory route window cache before clearing it.
const windowsKept = 512

type windowKey struct{ provider, kind, model, base, key string }

// windowHit caches a resolved route window, whether it fell back to DefaultContext, and the override pins active when resolved.
type windowHit struct {
	window  int
	at      time.Time
	assumed bool
	pins    windowPins
}

// WindowSet returns the context window configured in model or provider overrides, or false if none is set.
func (m *Models) WindowSet(cfg *config.Config, route provider.Route) (int, bool) {
	if n, ok := m.overrideInt(cfg, m.explicit(cfg, route), modelsconfig.OverrideContext); ok {
		return n, true
	}
	return m.overrideInt(cfg, m.every(cfg, route), modelsconfig.OverrideContext)
}

// ContextLength returns the resolved context window for the route's model, checking overrides, listings, learned limits, models.dev, local probes, and DefaultContext.
func (m *Models) ContextLength(ctx context.Context, cfg *config.Config, route provider.Route) int {
	n, _ := m.Window(ctx, cfg, route)
	return n
}

// Window returns the resolved context window and whether it is a DefaultContext fallback. Offline lookups do not update the cache.
func (m *Models) Window(ctx context.Context, cfg *config.Config, route provider.Route) (int, bool) {
	s := m.of(cfg)
	key := m.windowFor(cfg, route)
	pins := m.pins(cfg, route)
	s.mu.Lock()
	hit, ok := s.windows[key]
	s.mu.Unlock()
	if ok && hit.pins == pins && time.Since(hit.at) < windowTTL {
		return hit.window, hit.assumed
	}
	n, assumed := m.contextLength(ctx, cfg, route, pins)
	if IsOffline(ctx) {
		return n, assumed
	}
	s.mu.Lock()
	if _, kept := s.windows[key]; !kept && len(s.windows) >= windowsKept {
		clear(s.windows)
	}
	s.windows[key] = windowHit{window: n, at: time.Now(), assumed: assumed, pins: pins}
	s.mu.Unlock()
	return n, assumed
}

// Assumed reports whether the last cached window for route equals window and was a DefaultContext fallback.
func (m *Models) Assumed(cfg *config.Config, route provider.Route, window int) bool {
	s := m.of(cfg)
	key := m.windowFor(cfg, route)
	s.mu.Lock()
	defer s.mu.Unlock()
	hit, ok := s.windows[key]
	return ok && hit.assumed && hit.window == window
}

func (m *Models) windowFor(cfg *config.Config, route provider.Route) windowKey {
	return windowKey{route.Provider, route.Spec, route.Model, strings.TrimRight(route.BaseURL, "/"), m.identity(cfg, route)}
}

// contextLength resolves the route's context window and warns once if an override pin differs from the provider's advertised window.
func (m *Models) contextLength(ctx context.Context, cfg *config.Config, route provider.Route, pins windowPins) (int, bool) {
	if strings.TrimSpace(route.Model) == "" {
		logged := log.Info()
		if IsOffline(ctx) {
			logged = log.Debug()
		}
		logged.Msgf("Context window requested without a model, using default %s tokens", strs.Thousands(DefaultContext))
		return DefaultContext, true
	}
	if n := m.Facts(ctx, cfg, route).Window; n > 0 {
		if pin := cmp.Or(pins.own, pins.every); pin == n && !IsOffline(ctx) {
			m.warnPin(cfg, route, pin, m.Advertised(ctx, cfg, route))
		}
		return n, false
	}
	if !IsOffline(ctx) {
		m.defaulted(cfg, route)
	}
	return DefaultContext, true
}

// Largest returns the maximum accepted context window if it exceeds ContextLength, or 0 otherwise.
func (m *Models) Largest(ctx context.Context, cfg *config.Config, route provider.Route) int {
	if largest := m.Facts(ctx, cfg, route).Largest; largest > m.ContextLength(ctx, cfg, route) {
		return largest
	}
	return 0
}

// Usable returns the usable token budget for a request, applying the model's usable-context fraction when set.
func (m *Models) Usable(ctx context.Context, cfg *config.Config, route provider.Route) int {
	window := m.ContextLength(ctx, cfg, route)
	if share := m.Facts(ctx, cfg, route).Usable; share > 0 && share < 1 {
		return int(float64(window) * share)
	}
	return window
}

// defaulted logs a one-time warning per model and address when no source specifies a context window.
func (m *Models) defaulted(cfg *config.Config, route provider.Route) {
	base := strings.TrimRight(route.BaseURL, "/")
	s := m.of(cfg)
	s.mu.Lock()
	seen := s.defaulted[route.Model+"\x00"+base]
	s.defaulted[route.Model+"\x00"+base] = true
	s.mu.Unlock()
	if !seen {
		log.Warn().Str("model", route.Model).Str("address", cmp.Or(route.Address.Put(base), route.Provider)).
			Msgf("No source specifies a context window for this model, assuming %s tokens. Run /providers limits %s %s "+
				"context_window=<tokens> to set it.", strs.Thousands(DefaultContext), route.Provider, route.Model)
	}
}

// forgetWindows expires cached route windows so they are re-evaluated on the next lookup while preserving Assumed state.
func (s *state) forgetWindows() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, hit := range s.windows {
		hit.at = time.Time{}
		s.windows[key] = hit
	}
}
