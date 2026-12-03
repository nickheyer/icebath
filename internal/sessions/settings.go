package sessions

import (
	"encoding/json"
	"maps"

	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Key of a session's model settings holding the settings it runs with over those of its profile
const OverridesKey = "_settings"

// Key of a session's model settings holding the accounts it is on, by provider id, which a clone does not take
const SeatsKey = "_seats"

// Key of a session's model settings holding the shell of the client that sent its first message, which a clone does not take: the client
// that clones it sends its own
const ClientKey = "_client"

// Settings a session runs with over those of its profile. Values are what was chosen for the session itself, by a person, a chat's rules,
// a run or the program that launched it; Base is what the session took from its profile for every key it holds of its own when it first
// ran, under the values, so the profile's later changes reach new sessions alone while a row still tells a value chosen for the session
// from one it was started with. Bare leaves the profile's config files out, their defaults standing in for them, and Fixed says the base
// was taken
type Overrides struct {
	Values map[string]any `json:"values,omitempty"`
	Base   map[string]any `json:"base,omitempty"`
	Bare   bool           `json:"bare,omitempty"`
	Fixed  bool           `json:"fixed,omitempty"`
}

// What the session's record keeps of its own settings, nil when it keeps none
func OverridesOf(session *sessionsv1.Session) *Overrides {
	return OverridesIn(session.GetModelConfig())
}

// The settings the model settings text keeps, nil when it keeps none
func OverridesIn(raw string) *Overrides {
	var recorded struct {
		Overrides *Overrides `json:"_settings"`
	}
	if raw == "" || json.Unmarshal([]byte(raw), &recorded) != nil {
		return nil
	}
	return recorded.Overrides
}

// Layer the overrides set over the profile's settings, the values chosen for the session over its base, nil for none
func (o *Overrides) Layer() *config.Layer {
	if o == nil || len(o.Values) == 0 && len(o.Base) == 0 && !o.Bare {
		return nil
	}
	values := make(map[string]any, len(o.Base)+len(o.Values))
	maps.Copy(values, o.Base)
	maps.Copy(values, o.Values)
	return &config.Layer{Values: values, Bare: o.Bare}
}

// The overrides with the values chosen over their own, a nil value dropping its key, and whether the files are left out as bare says when
// given; the base stays as it is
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

// The overrides with the base fixed: each value given taking its key's place in the base, a nil value dropping it, and marked fixed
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

// A copy of the overrides that changes none of theirs, empty ones for none
func (o *Overrides) clone() *Overrides {
	copied := &Overrides{Values: map[string]any{}, Base: map[string]any{}}
	if o != nil {
		maps.Copy(copied.Values, o.Values)
		maps.Copy(copied.Base, o.Base)
		copied.Bare, copied.Fixed = o.Bare, o.Fixed
	}
	return copied
}

// Whether the key holds a value chosen for the session itself, rather than one it took from its profile or none
func (o *Overrides) Chosen(key string) bool {
	if o == nil {
		return false
	}
	_, ok := o.Values[key]
	return ok
}

// Whether the session took a value of the key from its profile when it was fixed
func (o *Overrides) Based(key string) bool {
	if o == nil {
		return false
	}
	_, ok := o.Base[key]
	return ok
}

// Whether the profile's config files are left out of the session's settings
func (o *Overrides) Bared() bool {
	return o != nil && o.Bare
}

// Whether the session's own settings were fixed when it first ran
func (o *Overrides) Settled() bool {
	return o != nil && o.Fixed
}

// Settings of the session: those of its profile with its own over them
func Settings(cfg *config.Config, session *sessionsv1.Session) *config.Config {
	return cfg.In(session.GetProfile()).With(OverridesOf(session).Layer())
}
