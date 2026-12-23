package models

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

const (
	// usageRefreshGap is the minimum interval between background usage refreshes per account.
	usageRefreshGap = 2 * time.Minute
	// usageStale is the age after which a usage reading is no longer considered live.
	usageStale = 15 * time.Minute
	// usageDeadline caps a single provider account usage fetch.
	usageDeadline = 10 * time.Second
)

// usageKey identifies an account usage cache slot by provider, account, and base URL.
type usageKey struct{ provider, account, base string }

type usageSlot struct {
	reading *provider.AccountUsage
	// started is when the fetch for reading began.
	started time.Time
	// tried tracks the last refresh attempt and whether one is in flight.
	tried    time.Time
	inflight bool
}

// usageSlot returns the cache key for the route's account.
func (m *Models) usageSlot(route provider.Route) usageKey {
	return usageKey{strings.ToLower(strings.TrimSpace(route.Provider)), strings.TrimSpace(route.Account), strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")}
}

// HasUsage reports whether the route's provider supports account usage queries.
func (m *Models) HasUsage(route provider.Route) bool {
	return m.Spec(route).AccountUsage != nil
}

// Usage fetches and caches current account usage limits for route, or returns nil on failure.
func (m *Models) Usage(ctx context.Context, cfg *config.Config, route provider.Route) *provider.AccountUsage {
	fetch := m.Spec(route).AccountUsage
	if fetch == nil {
		return nil
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(Routed(ctx, cfg, route), usageDeadline)
	defer cancel()
	reading, err := func() (reading *provider.AccountUsage, err error) {
		defer func() {
			// Replace panic values with a fixed message to avoid leaking credentials.
			if failure := recover(); failure != nil {
				err = &provider.APIError{Provider: route.Provider, Kind: provider.ErrUnknown, Own: true,
					Message: "Account usage fetch failed unexpectedly for " + route.Provider + "."}
			}
		}()
		return fetch(ctx, cfg, route)
	}()
	if err != nil {
		// Rate-limited pool credentials are expected to fail while cooling down, so log only at debug.
		if failure, held := errors.AsType[pooled](err); held {
			log.Debug().Str("provider", route.Provider).Str("error", failure.Error()).Msg("Account usage fetch failed")
			return nil
		}
		log.Warn().Str("provider", route.Provider).Str("error", provider.UsageFailure(err)).Msg("Account usage fetch failed")
		return nil
	}
	m.remember(cfg, route, reading, started)
	return reading
}

// pooled identifies credential pool errors that indicate rate-limited cooldown.
type pooled interface {
	error
	RateLimited() bool
}

// remember stores reading in the route's usage slot if valid and not older than the current entry.
func (m *Models) remember(cfg *config.Config, route provider.Route, reading *provider.AccountUsage, started time.Time) {
	if !reading.Available() {
		return
	}
	key := m.usageSlot(route)
	s := m.of(cfg)
	s.mu.Lock()
	defer s.mu.Unlock()
	slot := s.usage[key]
	if slot == nil {
		slot = &usageSlot{}
		s.usage[key] = slot
	}
	if slot.reading != nil && slot.started.After(started) {
		return
	}
	slot.reading, slot.started = reading, started
}

// CachedUsage returns the last stored usage reading for route, or nil.
func (m *Models) CachedUsage(cfg *config.Config, route provider.Route) *provider.AccountUsage {
	s := m.of(cfg)
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot := s.usage[m.usageSlot(route)]; slot != nil {
		return slot.reading
	}
	return nil
}

// StaleUsage reports whether reading is nil, un-timestamped, in the future, or older than usageStale.
func StaleUsage(reading *provider.AccountUsage) bool {
	if reading == nil || reading.Fetched.IsZero() {
		return true
	}
	age := time.Since(reading.Fetched)
	return age < 0 || age > usageStale
}

// RefreshUsage asynchronously refreshes usage for routes not recently attempted.
func (m *Models) RefreshUsage(ctx context.Context, cfg *config.Config, routes []provider.Route) {
	s := m.of(cfg)
	detached := context.WithoutCancel(ctx)
	for _, route := range routes {
		if !m.HasUsage(route) {
			continue
		}
		key := m.usageSlot(route)
		s.mu.Lock()
		slot := s.usage[key]
		if slot == nil {
			slot = &usageSlot{}
			s.usage[key] = slot
		}
		due := !slot.inflight && time.Since(slot.tried) >= usageRefreshGap
		if due {
			slot.inflight, slot.tried = true, time.Now()
		}
		s.mu.Unlock()
		if !due {
			continue
		}
		go func() {
			defer func() {
				s.mu.Lock()
				slot.inflight = false
				s.mu.Unlock()
			}()
			m.Usage(detached, cfg, route)
		}()
	}
}

// Identity returns a stable non-secret fingerprint for an API key.
func Identity(key string) string {
	if key = strings.TrimSpace(key); key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return "fp:" + hex.EncodeToString(sum[:])[:16]
}
