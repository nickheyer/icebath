package authority

import (
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// QueueMax caps queued inputs per session; additional admissions fail with queue_full after retry checks and before the gate.
const QueueMax = 32

// RetryHorizon is the retention duration for exact-retry replies and sweep tombstones before pruning.
const RetryHorizon = 7 * 24 * time.Hour

// Steering marks a queued admission passed to the active claim until it resolves to steered, interrupted, or re-queued.
const Steering = "steering"

// AdmittedField and AdmittedDetail identify the admission_conflict refusal returned when a request ID is reused with a different payload.
const (
	AdmittedField  = "request_id"
	AdmittedDetail = "this request id was already admitted with another payload"
)

// AdmittedConflict returns the admission_conflict refusal for a reused request ID with a mismatched payload.
func AdmittedConflict() *fault.Refusal {
	return fault.Refuse(fault.ReasonAdmissionConflict, AdmittedField, AdmittedDetail)
}

// OwnerRule supplies host ownership context used to match stored owner stamps against callers without reading host state directly.
type OwnerRule struct {
	// HostSubject is the OS subject for the machine owner: uid:<n> on Unix or sid:<sid> on Windows.
	HostSubject string
	// LoginProviders lists sign-in providers with stamps mapping to the machine owner.
	LoginProviders map[string]bool
}

// LocalSources returns the source labels of the sessions a person holds directly: those of a client app, a command-line client and a
// code editor (surface.Direct).
func LocalSources() []string {
	return surface.Direct()
}

// LocalSource reports whether source is in LocalSources.
func LocalSource(source string) bool {
	return slices.Contains(LocalSources(), source)
}

// SurfaceKey and ClientKey locate the transient client stamp excluded from exact-retry input digests.
const (
	SurfaceKey = "surface_v1"
	ClientKey  = "client"
)

// RetryInput returns payload without surface_v1.client (and without surface_v1 if empty) for exact-retry fingerprinting.
// Unstamped payloads are returned unchanged; modified payloads preserve their top-level map or *jsonx.Object container type.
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

// derefLimit matches jsonx's pointer dereference cap.
const derefLimit = 10000

// jsonObject extracts keys and a value lookup from a *jsonx.Object or string-keyed Go map (dereferencing pointers).
// Go map keys are returned sorted.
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

// shaped returns o if v is a *jsonx.Object, or a plain map[string]any copy otherwise.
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
