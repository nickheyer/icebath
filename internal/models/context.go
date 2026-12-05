package models

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// DefaultContext is the window assumed when no source states a window for the model.
	DefaultContext = 256_000
	// MinimumContext is the least window a session, a model switch or a job accepts.
	MinimumContext = 64_000
)

// windowTTL is how long a window found for a route is used before it is found again.
const windowTTL = 5 * time.Minute

type windowKey struct{ provider, kind, model, base, key string }

type windowHit struct {
	window int
	at     time.Time
}

// WindowSet returns the context window the profile's overrides set for the route's model, otherwise for every model on its provider. ok
// is false when the overrides do not set a window.
func (m *Models) WindowSet(cfg *config.Config, route provider.Route) (int, bool) {
	if n, ok := m.overrideInt(cfg, m.explicit(cfg, route), modelsconfig.OverrideContext); ok {
		return n, true
	}
	return m.overrideInt(cfg, m.every(cfg, route), modelsconfig.OverrideContext)
}

// ContextLength returns the tokens the route's model takes in at once: the window the profile's overrides set, otherwise the window the
// provider's listing states, then a window a refusal of the provider taught, then the models.dev registry's window, then the window a
// server on this machine reports, otherwise DefaultContext. A window a refusal taught is also the most the listing's or the registry's
// window can give. The window found is used for five minutes, or until a window is learned or forgotten.
func (m *Models) ContextLength(ctx context.Context, cfg *config.Config, route provider.Route) int {
	s := m.of(cfg)
	key := windowKey{route.Provider, route.Spec, route.Model, strings.TrimRight(route.BaseURL, "/"), fingerprint(route.APIKey)}
	s.mu.Lock()
	hit, ok := s.windows[key]
	s.mu.Unlock()
	if ok && time.Since(hit.at) < windowTTL {
		return hit.window
	}
	n := m.contextLength(ctx, cfg, route)
	s.mu.Lock()
	s.windows[key] = windowHit{n, time.Now()}
	s.mu.Unlock()
	return n
}

func (m *Models) contextLength(ctx context.Context, cfg *config.Config, route provider.Route) int {
	if strings.TrimSpace(route.Model) == "" {
		log.Info().Msgf("A context window was requested without a model, so %s tokens, the default window, was used", strs.Thousands(DefaultContext))
		return DefaultContext
	}
	if n := m.Facts(ctx, cfg, route).Window; n > 0 {
		return n
	}
	m.defaulted(cfg, route)
	return DefaultContext
}

// Largest returns the window the route's provider accepts for the model when a request asks for a window above ContextLength. It is 0
// when no source states a larger window.
func (m *Models) Largest(ctx context.Context, cfg *config.Config, route provider.Route) int {
	if largest := m.Facts(ctx, cfg, route).Largest; largest > m.ContextLength(ctx, cfg, route) {
		return largest
	}
	return 0
}

// Usable returns the tokens a request on the route may fill: the share of the window the provider lets a request use, when its listing
// states one, otherwise the whole window.
func (m *Models) Usable(ctx context.Context, cfg *config.Config, route provider.Route) int {
	window := m.ContextLength(ctx, cfg, route)
	if share := m.Facts(ctx, cfg, route).Usable; share > 0 && share < 1 {
		return int(float64(window) * share)
	}
	return window
}

// defaulted warns once for each model and address that the default window replaces a window no source states. The address is logged
// in the settings' spelling, every ${NAME} kept.
func (m *Models) defaulted(cfg *config.Config, route provider.Route) {
	base := strings.TrimRight(route.BaseURL, "/")
	s := m.of(cfg)
	s.mu.Lock()
	seen := s.defaulted[route.Model+"\x00"+base]
	s.defaulted[route.Model+"\x00"+base] = true
	s.mu.Unlock()
	if !seen {
		log.Warn().Str("model", route.Model).Str("address", cmp.Or(route.Address.Put(base), route.Provider)).
			Msgf("A model's context window is not stated by any source, so %s tokens was assumed. Set its Context window under model "+
				"limits in /providers to change it", strs.Thousands(DefaultContext))
	}
}

// forgetWindows forgets the windows found for routes, so they are found again.
func (s *state) forgetWindows() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.windows)
}
