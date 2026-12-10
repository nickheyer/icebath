package transport

import (
	"maps"

	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Registrant whose wire keeps the native blocks of a reply's tool calls in its carrier, replayed ahead of the calls themselves
type Rewriter interface {
	// The carrier without the blocks of the dropped calls and with the block of each split call replaced by one block per child that is not
	// dropped, every other block and the order kept. The carrier as given when it names none of them, nil when nothing is left
	Rewrite(carrier []byte, dropped map[string]bool, split map[string][]*sessionsv1.ToolCall) []byte
}

// Rewrites each carrier of the message with the registrant of the wire that keeps it, before the message is stored: the calls dropped, by
// id, lose their blocks, and each call split, by the id it had, gets one block per child. A carrier no registrant rewrites stays as it is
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

// Registrant that keeps verdicts about a session on its route, such as whether the provider refuses the session's replayed reasoning
type Mover interface {
	// Forgets the verdicts about the session, which moved to another route and starts there with none
	Moved(session string)
}

// Tells every registrant that keeps verdicts about sessions that the session moved to another route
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

// Registrant whose carrier the continuation of an unfinished reply merges into the row of the reply it continues, as that row may hold the
// only checkpoint of the provider's compaction
type Merger interface {
	// The carriers of the merged row it merges its own way, by key, from the prior row's and the incoming reply's. A key given nil or empty
	// is left out of the row
	Merge(mode provider.APIMode, prior, incoming map[string][]byte) map[string][]byte
}

// Carriers of the row the continuation's reply is merged into: each the incoming reply keeps, otherwise the prior row's, with those the
// registrant of the route's wire merges its own way merged. nil when none is left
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

// Registrant whose wire cut from a request replayed blobs the provider refused, named by digest in Response.Dropped, which the stored rows
// keep in its carrier and must not send again after a restart
type Dropper interface {
	// The key of the carrier the blobs are kept under, and what drops them from such a carrier: the carrier without them and whether it held
	// any, nil when nothing is left
	Drop(mode provider.APIMode, digests []string) (key string, drop func(carrier []byte) ([]byte, bool))
}

// Carrier key and drop of the blobs named by digest, from the registrant of the route's wire, for the stored rows of the session. false
// when no digest is given or that registrant drops nothing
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

// Registrant whose wire pools its connections, which it can close after a transient transport failure so the next request dials anew
type Rebuilder interface {
	// Closes the idle connections the wire pools and forgets them, false when it held none
	Rebuild(route provider.Route) bool
}

// Closes the pooled connections of the route's wire after a transient transport failure, so the route's next request goes out on new ones.
// true when the wire held connections
func (r *Registry) Rebuild(route provider.Route) bool {
	route = wired(route, r.addressed(route)...)
	rebuilder, ok := r.serving(route.Mode).(Rebuilder)
	return ok && rebuilder.Rebuild(route)
}

// Registrants of the registry and of the registries nested in it, in the order they were registered. nil for no registry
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

// Registrant whose factory makes the clients of the mode: the last one to register it, as Factories keeps. nil when none does
func (r *Registry) serving(mode provider.APIMode) Registrant {
	var found Registrant
	for _, registrant := range r.wires() {
		if _, ok := registrant.Factories()[mode]; ok {
			found = registrant
		}
	}
	return found
}
