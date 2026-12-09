package server

import (
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Keeps what the provider's answer to a call of the session says as it opens, whatever its status, so a refused, stopped or retried answer
// counts too: the rate limits it states, in its headers or as the provider reports them otherwise, and a hit of the provider's response
// cache. A parse that finds no limits keeps the last known ones
func (a *Agent) opened(r *run, route provider.Route, event provider.StreamEvent) {
	limits := event.Limits
	if limits == nil && len(event.Header) > 0 {
		limits = provider.ParseRateLimits(event.Header, route.Provider, time.Now())
	}
	var status string
	if len(event.Header) > 0 {
		if spec, ok := a.providers.RouteSpec(route); ok && spec.CacheHeader != "" {
			status = strings.ToUpper(strings.TrimSpace(event.Header.Get(spec.CacheHeader)))
		}
	}
	r.mu.Lock()
	r.opened = true
	if limits != nil {
		r.spent.limits = limits
	}
	if status == "HIT" {
		r.spent.cacheHits++
	}
	hits := r.spent.cacheHits
	r.mu.Unlock()
	switch {
	case status == "HIT":
		log.Info().Str("provider", route.Provider).Msgf("Provider response cache HIT (total: %d)", hits)
	case status != "":
		log.Debug().Str("provider", route.Provider).Msg("Provider response cache " + status)
	}
}

// Readies the session for a call about to go out, whose answer is not told yet
func (a *Agent) unheard(r *run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opened = false
}

// Whether the answer to the call in flight was told as it opened, so its headers are not read a second time once the call ends
func (a *Agent) heard(r *run) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.opened
}
