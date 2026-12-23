package auxiliary

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// learning tracks temporary per-profile route outages within the running process.
// Credit and auth refusals are stored on account status; model capability refusals are saved in learned model facts.
type learning struct {
	mu      sync.Mutex
	outages map[string][]outage
}

// outage records a temporarily quarantined backend scope and its expiration time.
type outage struct {
	identity provider.Identity
	scope    provider.Scope
	until    time.Time
	reason   string
}

func newLearning() *learning {
	return &learning{outages: map[string][]outage{}}
}

// covers reports whether candidate falls within the quarantined scope of this outage.
func (o outage) covers(candidate provider.Identity) bool {
	return provider.Skip(candidate, o.identity, o.scope)
}

// learned returns the host's outage tracker, or a registry-local tracker if unattached.
func (r *Registry) learned() *learning {
	if r.host != nil {
		return r.host.learning
	}
	r.once.Do(func() { r.own = newLearning() })
	return r.own
}

// mark quarantines failed's backend scope on profile for duration d, replacing any prior entry for the same scope.
func (s *learning) mark(profile string, failed outage, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	failed.until = time.Now().Add(d)
	kept := slices.DeleteFunc(s.live(profile), func(o outage) bool { return o.identity == failed.identity && o.scope == failed.scope })
	s.outages[profile] = append(kept, failed)
}

// out returns the active quarantine reason and remaining duration for candidate on profile, or false if none.
func (s *learning) out(profile string, candidate provider.Identity) (string, time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.live(profile) {
		if o.covers(candidate) {
			return o.reason, time.Until(o.until), true
		}
	}
	return "", 0, false
}

// live prunes expired outages for profile and returns active ones. Caller must hold s.mu.
func (s *learning) live(profile string) []outage {
	now := time.Now()
	kept := slices.DeleteFunc(s.outages[profile], func(o outage) bool { return !o.until.After(now) })
	if len(kept) == 0 {
		delete(s.outages, profile)
		return nil
	}
	s.outages[profile] = kept
	return kept
}

// identity returns the backend identity for route and whether its base URL is user-configured (non-vendor).
func (c *Client) identity(route provider.Route) (provider.Identity, bool) {
	identity := provider.IdentityOf(route)
	if instance, ok := c.Providers.Instance(c.Config, route.Provider); ok {
		identity.Vendor = !instance.Own
		return identity, instance.Own
	}
	spec, ok := c.Providers.RouteSpec(route)
	return identity, ok && spec.Own()
}

// struck builds an outage entry from a failed route and error.
func (c *Client) struck(route provider.Route, err error) outage {
	identity, own := c.identity(route)
	return outage{identity: identity, scope: scopeOf(err, own)}
}

// scopeOf determines the backend quarantine scope for err.
func scopeOf(err error, own bool) provider.Scope {
	unavailable, refused := errors.AsType[*Unavailable](err)
	switch {
	case refused && unavailable.stop() == credentials.StopWaiting:
		return provider.ScopeModel
	case refused && unavailable.stop() == credentials.StopBilling, !refused && paymentError(err):
		return provider.ScopeOf(&provider.APIError{Kind: provider.ErrQuota}, own)
	case refused:
		return provider.ScopeCredential
	}
	failure, _ := errors.AsType[*provider.APIError](err)
	return provider.ScopeOf(failure, own)
}

// facts returns known metadata and learned capabilities for route's model.
func (c *Client) facts(ctx context.Context, route provider.Route) provider.Facts {
	if catalog := c.Tasks.catalog(); catalog != nil {
		return catalog.Facts(ctx, c.Config, route)
	}
	return provider.Facts{ID: route.Model}
}

// learn persists a model capability update to the catalog.
func (c *Client) learn(route provider.Route, change func(learned *provider.Facts)) {
	if catalog := c.Tasks.catalog(); catalog != nil {
		catalog.Learn(c.Config, route, change)
	}
}
