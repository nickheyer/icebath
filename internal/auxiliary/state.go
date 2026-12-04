package auxiliary

import (
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// What the calls of every task learn as they go, kept by the host while icebath runs: routes skipped for a while after they failed for a
// reason that passes, and what each route turned down. A refusal for want of credit is kept with the account's status instead, where every
// request of the profile sees it
type learning struct {
	mu      sync.Mutex
	outages map[string]outage
	refused map[string]bool
}

type outage struct {
	until  time.Time
	reason string
}

func newLearning() *learning {
	return &learning{outages: map[string]outage{}, refused: map[string]bool{}}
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

// Remembers that a route turned down a part of the request, such as the temperature, so later calls leave it out
func (s *learning) refuse(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused[key] = true
}

func (s *learning) refuses(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused[key]
}

// Whether calls of the profile learned that the route cannot switch reasoning off for its model, so they send the weakest effort instead
func (r *Registry) Floored(profile string, route provider.Route) bool {
	return r.learned().refuses(floorKey(profile, route))
}

// Remembers for the calls of the profile that the route cannot switch reasoning off for its model
func (r *Registry) Floor(profile string, route provider.Route) {
	r.learned().refuse(floorKey(profile, route))
}

// Key of what calls learned of the route's model and reasoning switched off, the one a refused call keeps
func floorKey(profile string, route provider.Route) string {
	return profile + "/" + candidate{route: route}.key() + "/" + strings.ToLower(route.Model[strings.LastIndex(route.Model, "/")+1:]) + "/floor"
}
