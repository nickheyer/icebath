package authority

import (
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// QueueMax caps the queued inputs for one session. An admission past the cap is refused as queue_full, after the exact-retry replay and
// before the gate.
const QueueMax = 32

// RetryHorizon is how long an exact retry gets the settled reply byte for byte, and how long a tombstone from a sweep lasts before the
// reaper deletes it.
const RetryHorizon = 7 * 24 * time.Hour

// Steering is the outcome for a queued admission that the session passed to the running claim on its queue. The admission stays bound to
// the epoch and the generation for that claim until it settles to steered or interrupted, or returns to the queue.
const Steering = "steering"

// AdmittedField and AdmittedDetail are the field and the detail for the one admission_conflict that proves a request was already
// admitted: the principal sent this request id to this session before, with another payload. Every other admission conflict, over a
// route, a binding or a lineage, carries another field, so a client can rely on the field to find this case.
const (
	AdmittedField  = "request_id"
	AdmittedDetail = "this request id was already admitted with another payload"
)

// AdmittedConflict returns the admission_conflict refusal that proves the request was already admitted. errors.Is matches every refusal
// with that reason, field and detail against it.
func AdmittedConflict() *fault.Refusal {
	return fault.Refuse(fault.ReasonAdmissionConflict, AdmittedField, AdmittedDetail)
}

// OwnerRule is the host data that the owner rule reads when it decides whether a stored owner stamp belongs to a caller: a history
// binding subject, or the user id on a session without a route. The caller builds it, and every operation that compares a stored owner
// takes it in its arguments, so the rule never reads host state on its own.
type OwnerRule struct {
	// HostSubject is the operating system subject for the machine owner: uid:<n> on unix and sid:<sid> on windows
	HostSubject string
	// LoginProviders lists the sign-in providers with stamps that identify the machine owner
	LoginProviders map[string]bool
}

// LocalSources returns the surface labels for sessions a user runs at this computer: the terminal app, the command line and its
// one-question form, the plain local label, the desktop and a code editor. A session with such a label and no route is owner history,
// and a native resume adopts it under a new receipt.
func LocalSources() []string {
	return []string{"tui", "cli", "oneshot", "local", "desktop", "acp"}
}

// LocalSource reports whether source is a label in LocalSources.
func LocalSource(source string) bool {
	return slices.Contains(LocalSources(), source)
}

// SurfaceKey is the input payload key for the surface record, and ClientKey is the key inside that record for the stamp that identifies
// the connection behind the request.
const (
	SurfaceKey = "surface_v1"
	ClientKey  = "client"
)

// RetryInput returns the part of an input payload that is its exact-retry identity: the payload without the client stamp at
// surface_v1.client, and without surface_v1 when no other key is left in it. An app updated between a send and its retry still sends
// the same request, so the stamp stays out of the digest. The stored payload keeps the stamp. A payload without a stamp is returned
// unchanged, so the digest over a payload that never had a stamp does not move. An object is a *jsonx.Object, or a Go map with string
// keys behind any pointers. A changed payload comes back as a new *jsonx.Object when the original is a *jsonx.Object, and as a new
// map[string]any otherwise.
func RetryInput(payload any) any {
	keys, get, ok := jsonObject(payload)
	if !ok {
		return payload
	}
	surface, _ := get(SurfaceKey)
	inner, lookup, ok := jsonObject(surface)
	if !ok {
		return payload
	}
	if _, stamped := lookup(ClientKey); !stamped {
		return payload
	}
	rest := jsonx.NewObject()
	for _, key := range inner {
		if key != ClientKey {
			value, _ := lookup(key)
			rest.Set(key, value)
		}
	}
	out := jsonx.NewObject()
	for _, key := range keys {
		if key != SurfaceKey {
			value, _ := get(key)
			out.Set(key, value)
		}
	}
	if rest.Len() > 0 {
		out.Set(SurfaceKey, shaped(surface, rest))
	}
	return shaped(payload, out)
}

// derefLimit caps the pointers that jsonObject follows, the same cap jsonx applies when it reads a value
const derefLimit = 10000

// jsonObject returns the keys in v and a lookup for their values when v is a JSON object: a *jsonx.Object, or a Go map with string
// keys behind any pointers. A Go map has no key order, so its keys come sorted
func jsonObject(v any) ([]string, func(string) (any, bool), bool) {
	for range derefLimit {
		switch x := v.(type) {
		case *jsonx.Object:
			if x == nil {
				return nil, nil, false
			}
			return x.Keys(), x.Get, true
		case map[string]any:
			return slices.Sorted(maps.Keys(x)), func(key string) (any, bool) {
				value, ok := x[key]
				return value, ok
			}, true
		}
		r := reflect.ValueOf(v)
		switch {
		case !r.IsValid():
			return nil, nil, false
		case r.Kind() == reflect.Pointer && !r.IsNil():
			v = r.Elem().Interface()
			continue
		case r.Kind() != reflect.Map || r.Type().Key().Kind() != reflect.String:
			return nil, nil, false
		}
		keys := make([]string, 0, r.Len())
		for _, key := range r.MapKeys() {
			keys = append(keys, key.String())
		}
		slices.Sort(keys)
		return keys, func(key string) (any, bool) {
			value := r.MapIndex(reflect.ValueOf(key).Convert(r.Type().Key()))
			if !value.IsValid() {
				return nil, false
			}
			return value.Interface(), true
		}, true
	}
	return nil, nil, false
}

// shaped returns o when v is a *jsonx.Object, and otherwise a map[string]any with the same keys and values
func shaped(v any, o *jsonx.Object) any {
	if _, ok := v.(*jsonx.Object); ok {
		return o
	}
	plain := make(map[string]any, o.Len())
	for _, key := range o.Keys() {
		plain[key] = o.Value(key)
	}
	return plain
}
