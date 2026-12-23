package server

import (
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// opened records rate limits and response cache hit status from the initial stream response headers.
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

// unheard resets the stream-opened flag before a new provider request.
func (a *Agent) unheard(r *run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opened = false
}

// heard reports whether stream headers were already processed for the active call.
func (a *Agent) heard(r *run) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.opened
}
