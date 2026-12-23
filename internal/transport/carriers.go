package transport

import (
	"maps"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Rewriter updates carrier payloads that store native tool call blocks replayed before tool calls.
type Rewriter interface {
	// Rewrite removes dropped tool call blocks and replaces split calls with one block per kept child.
	Rewrite(carrier []byte, dropped map[string]bool, split map[string][]*sessionsv1.ToolCall) []byte
}

// Rewrite updates each message carrier using the matching mode registrant before persistence.
func (r *Registry) Rewrite(m *sessionsv1.Message, dropped map[string]bool, split map[string][]*sessionsv1.ToolCall) {
	if m == nil || len(m.Carriers) == 0 || (len(dropped) == 0 && len(split) == 0) {
		return
	}
	for key, carrier := range m.Carriers {
		rewriter, ok := r.serving(provider.APIMode(key)).(Rewriter)
		if !ok {
			continue
		}
		if rewritten := rewriter.Rewrite(carrier, dropped, split); len(rewritten) > 0 {
			m.Carriers[key] = rewritten
		} else {
			delete(m.Carriers, key)
		}
	}
	if len(m.Carriers) == 0 {
		m.Carriers = nil
	}
}

// Mover clears session-specific transport state when a session switches routes.
type Mover interface {
	// Moved clears cached verdicts for session.
	Moved(session string)
}

// Moved notifies all Mover registrants that session switched routes.
func (r *Registry) Moved(session string) {
	if session == "" {
		return
	}
	for _, registrant := range r.wires() {
		if mover, ok := registrant.(Mover); ok {
			mover.Moved(session)
		}
	}
}

// Merger combines prior and incoming carriers when continuing an incomplete response.
type Merger interface {
	// Merge combines prior and incoming carriers by key; empty values omit the key.
	Merge(mode provider.APIMode, prior, incoming map[string][]byte) map[string][]byte
}

// Merge combines prior and incoming carriers for route, delegating custom merges to a Merger registrant.
func (r *Registry) Merge(route provider.Route, prior, incoming map[string][]byte) map[string][]byte {
	merged := make(map[string][]byte, len(prior)+len(incoming))
	maps.Copy(merged, prior)
	maps.Copy(merged, incoming)
	mode := wired(route, r.addressed(route)...).Mode
	if merger, ok := r.serving(mode).(Merger); ok {
		for key, carrier := range merger.Merge(mode, prior, incoming) {
			if len(carrier) == 0 {
				delete(merged, key)
				continue
			}
			merged[key] = carrier
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// Dropper strips rejected replay blobs identified by digest from stored message carriers.
type Dropper interface {
	// Drop returns the carrier key and a function that strips the given digests from a carrier.
	Drop(mode provider.APIMode, digests []string) (key string, drop func(carrier []byte) ([]byte, bool))
}

// Drop returns the carrier key and digest-stripping function for route from its Dropper registrant.
func (r *Registry) Drop(route provider.Route, digests []string) (key string, drop func(carrier []byte) ([]byte, bool), ok bool) {
	if len(digests) == 0 {
		return "", nil, false
	}
	mode := wired(route, r.addressed(route)...).Mode
	dropper, found := r.serving(mode).(Dropper)
	if !found {
		return "", nil, false
	}
	key, drop = dropper.Drop(mode, digests)
	if key == "" || drop == nil {
		return "", nil, false
	}
	return key, drop, true
}

// Rebuilder closes pooled idle connections after transient transport failures.
type Rebuilder interface {
	// Rebuild closes and clears idle connections for route, returning false if none were open.
	Rebuild(route provider.Route) bool
}

// Rebuild closes pooled idle connections for route so the next request opens fresh connections.
func (r *Registry) Rebuild(route provider.Route) bool {
	route = wired(route, r.addressed(route)...)
	rebuilder, ok := r.serving(route.Mode).(Rebuilder)
	return ok && rebuilder.Rebuild(route)
}

// wires returns all leaf Registrant values across nested registries in registration order.
func (r *Registry) wires() []Registrant {
	if r == nil {
		return nil
	}
	var out []Registrant
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.wires()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// serving returns the last registered Registrant providing a factory for mode.
func (r *Registry) serving(mode provider.APIMode) Registrant {
	var found Registrant
	for _, registrant := range r.wires() {
		if _, ok := registrant.Factories()[mode]; ok {
			found = registrant
		}
	}
	return found
}
