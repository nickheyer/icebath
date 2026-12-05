package auxiliary

import (
	"context"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// learning records the routes that the tasks' calls skip for a while after a failure that passes, kept by the host while icebath runs. A
// refusal for lack of credit is saved with the account's status instead, and a provider's refusal for a model is saved with the model's
// learned facts, so every later request sees them.
type learning struct {
	mu      sync.Mutex
	outages map[string]outage
}

type outage struct {
	until  time.Time
	reason string
}

func newLearning() *learning {
	return &learning{outages: map[string]outage{}}
}

// What the calls of the tasks of the registry learned: the host's, otherwise the registry's own for a registry of no host
func (r *Registry) learned() *learning {
	if r.host != nil {
		return r.host.learning
	}
	r.once.Do(func() { r.own = newLearning() })
	return r.own
}

// Skips the route of the key for the time given
func (s *learning) mark(key, reason string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outages[key] = outage{until: time.Now().Add(d), reason: reason}
}

// Why the route of the key is skipped and for how much longer, false once it is back
func (s *learning) out(key string) (string, time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.outages[key]
	if !ok {
		return "", 0, false
	}
	left := time.Until(o.until)
	if left <= 0 {
		delete(s.outages, key)
		return "", 0, false
	}
	return o.reason, left, true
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
