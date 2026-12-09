package auxiliary

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// learning records the backends that the tasks' calls skip for a while after a failure that passes, for each profile, kept by the host
// while icebath runs. A refusal for lack of credit and a refused sign-in are saved with the account's status instead, and a provider's
// refusal for a model is saved with the model's learned facts, so every later request sees them.
type learning struct {
	mu      sync.Mutex
	outages map[string][]outage
}

// outage is a backend that failed: who it is, the part of it that the failure is evidence against, until when calls skip it, and why
type outage struct {
	identity provider.Identity
	scope    provider.Scope
	until    time.Time
	reason   string
}

func newLearning() *learning {
	return &learning{outages: map[string][]outage{}}
}

// covers reports whether trying the candidate would repeat the failure: the candidate is the backend that failed, along the part of it
// that the failure is evidence against
func (o outage) covers(candidate provider.Identity) bool {
	return provider.Skip(candidate, o.identity, o.scope)
}

// What the calls of the tasks of the registry learned: the host's, otherwise the registry's own for a registry of no host
func (r *Registry) learned() *learning {
	if r.host != nil {
		return r.host.learning
	}
	r.once.Do(func() { r.own = newLearning() })
	return r.own
}

// Skips the failed backend on the profile for the time given, along the part of it that the failure is evidence against. A later failure
// of the same backend in the same part replaces the earlier one
func (s *learning) mark(profile string, failed outage, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	failed.until = time.Now().Add(d)
	kept := slices.DeleteFunc(s.live(profile), func(o outage) bool { return o.identity == failed.identity && o.scope == failed.scope })
	s.outages[profile] = append(kept, failed)
}

// Why calls on the profile skip the candidate and for how much longer, false while no outage that lasts covers it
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

// The outages of the profile that last, those that ended dropped. The caller holds the lock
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

// identity returns the backend that the route reaches, and whether the address of its provider is the user's to give. A provider of the
// profile whose kind leaves the address to the user is no vendor's, whatever address it was given
func (c *Client) identity(route provider.Route) (provider.Identity, bool) {
	identity := provider.IdentityOf(route)
	if instance, ok := c.Providers.Instance(c.Config, route.Provider); ok {
		identity.Vendor = !instance.Own
		return identity, instance.Own
	}
	spec, ok := c.Providers.RouteSpec(route)
	return identity, ok && spec.Own()
}

// struck returns what the failure of a call on the route is evidence against: the route's backend, in the part that the failure names
func (c *Client) struck(route provider.Route, err error) outage {
	identity, own := c.identity(route)
	return outage{identity: identity, scope: scopeOf(err, own)}
}

// scopeOf returns the part of a backend that a failed call is evidence against. A provider that can't take the call now because every
// account waits out a limit is so for the model, and the accounts themselves refuse every other model they can't take. One that lacks a
// sign-in or an account is so for its credential. A refusal for credit is read as provider.ScopeOf reads a quota failure, whatever kind
// the wire gave it: the credential's, and the address's on a provider whose address is the user's own (own). Every other failure is as
// provider.ScopeOf reads it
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

// facts returns everything known about the route's model. It has the model's id alone for a client without a host.
func (c *Client) facts(ctx context.Context, route provider.Route) provider.Facts {
	if catalog := c.Tasks.catalog(); catalog != nil {
		return catalog.Facts(ctx, c.Config, route)
	}
	return provider.Facts{ID: route.Model}
}

// learn saves what a refusal by the route's provider taught about the route's model with the model's learned facts.
func (c *Client) learn(route provider.Route, change func(learned *provider.Facts)) {
	if catalog := c.Tasks.catalog(); catalog != nil {
		catalog.Learn(c.Config, route, change)
	}
}
