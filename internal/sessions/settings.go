package sessions

import (
	"encoding/json"
	"maps"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// OverridesKey is the model_config key storing per-session setting overrides over profile defaults.
const OverridesKey = "_settings"

// SeatsKey is the model_config key storing active provider accounts by provider ID, omitted on clone.
const SeatsKey = "_seats"

// ClientKey is the model_config key storing the initial client shell environment, omitted on clone.
const ClientKey = "_client"

// Overrides stores per-session configuration layered over profile settings. Values holds explicit session choices, Base holds the initial
// profile baseline captured on first run, Bare ignores profile config files, and Fixed indicates Base has been captured.
type Overrides struct {
	Values map[string]any `json:"values,omitempty"`
	Base   map[string]any `json:"base,omitempty"`
	Bare   bool           `json:"bare,omitempty"`
	Fixed  bool           `json:"fixed,omitempty"`
}

// OverridesOf returns the parsed Overrides from session's model_config, or nil if unset.
func OverridesOf(session *sessionsv1.Session) *Overrides {
	return OverridesIn(session.GetModelConfig())
}

// OverridesIn parses Overrides from raw model_config JSON, or returns nil if empty or invalid.
func OverridesIn(raw string) *Overrides {
	var recorded struct {
		Overrides *Overrides `json:"_settings"`
	}
	if raw == "" || json.Unmarshal([]byte(raw), &recorded) != nil {
		return nil
	}
	return recorded.Overrides
}

// Layer returns a config.Layer applying Values over Base (or nil if empty and not Bare).
func (o *Overrides) Layer() *config.Layer {
	if o == nil || len(o.Values) == 0 && len(o.Base) == 0 && !o.Bare {
		return nil
	}
	values := make(map[string]any, len(o.Base)+len(o.Values))
	maps.Copy(values, o.Base)
	maps.Copy(values, o.Values)
	return &config.Layer{Values: values, Bare: o.Bare}
}

// Merge returns a copy of o with values merged into Values (nil deletes keys) and Bare optionally updated, leaving Base unchanged.
func (o *Overrides) Merge(values map[string]any, bare *bool) *Overrides {
	merged := o.clone()
	for key, value := range values {
		if value == nil {
			delete(merged.Values, key)
		} else {
			merged.Values[key] = value
		}
	}
	if bare != nil {
		merged.Bare = *bare
	}
	return merged
}

// Fix returns a copy of o with base merged into Base (nil deletes keys) and Fixed set to true.
func (o *Overrides) Fix(base map[string]any) *Overrides {
	fixed := o.clone()
	for key, value := range base {
		if value == nil {
			delete(fixed.Base, key)
		} else {
			fixed.Base[key] = value
		}
	}
	fixed.Fixed = true
	return fixed
}

// clone returns a shallow copy of o, or an empty Overrides if o is nil.
func (o *Overrides) clone() *Overrides {
	copied := &Overrides{Values: map[string]any{}, Base: map[string]any{}}
	if o != nil {
		maps.Copy(copied.Values, o.Values)
		maps.Copy(copied.Base, o.Base)
		copied.Bare, copied.Fixed = o.Bare, o.Fixed
	}
	return copied
}

// Chosen reports whether key is explicitly set in Values.
func (o *Overrides) Chosen(key string) bool {
	if o == nil {
		return false
	}
	_, ok := o.Values[key]
	return ok
}

// Based reports whether key was captured in Base.
func (o *Overrides) Based(key string) bool {
	if o == nil {
		return false
	}
	_, ok := o.Base[key]
	return ok
}

// Bared reports whether profile config files are excluded for this session.
func (o *Overrides) Bared() bool {
	return o != nil && o.Bare
}

// Settled reports whether the session baseline has been captured.
func (o *Overrides) Settled() bool {
	return o != nil && o.Fixed
}

// Settings returns the effective Config for session by layering its Overrides over its profile.
func Settings(cfg *config.Config, session *sessionsv1.Session) *config.Config {
	return cfg.In(session.GetProfile()).With(OverridesOf(session).Layer())
}
