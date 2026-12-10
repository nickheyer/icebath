package reach

import (
	"encoding/json"
	"errors"
	"maps"
)

// Model switch scopes: current session, profile-wide default, or next reply only.
const (
	Session = "session"
	Global  = "global"
	Once    = "once"
)

// Resolves the switch scope from /model flags, rejecting incompatible flag combinations.
func Of(global, session, once, target bool, fallback string) (string, error) {
	switch {
	case once && global:
		return "", errors.New("/model --once cannot be combined with --global. Pick the model for the next reply or for the profile.")
	case once && !target:
		return "", errors.New("/model --once requires a model or provider for the next reply.")
	case global && !target:
		return "", errors.New("/model --global requires a model or provider to set as the profile default.")
	case once:
		return Once, nil
	case session:
		return Session, nil
	case global:
		return Global, nil
	}
	return fallback, nil
}

// Default returns the default switch scope: Global when saves is true or the profile has no model/provider, otherwise Session.
func Default(saves, unset bool) string {
	if saves || unset {
		return Global
	}
	return Session
}

// Change stores session-level and profile-level setting updates. Setting a key to nil deletes it from session settings.
type Change struct {
	Own     map[string]any
	Profile map[string]any
}

// Pick builds the setting changes for values at the given scope. Session updates own settings and clears any pending once override. Global updates profile settings and clears matching own overrides. Once stores the override in once until the next reply consumes it.
func Pick(reach string, values map[string]any, once string) Change {
	change := Change{Own: map[string]any{}, Profile: map[string]any{}}
	switch reach {
	case Global:
		for key, value := range values {
			change.Profile[key] = value
			change.Own[key] = nil
		}
		change.Own[once] = nil
	case Once:
		change.Own[once] = Kept{Values: maps.Clone(values)}.String()
	default:
		maps.Copy(change.Own, values)
		change.Own[once] = nil
	}
	return change
}

// Kept records a pending or active --once model override along with the prior session values to restore.
type Kept struct {
	Values map[string]any `json:"values"`
	Before map[string]any `json:"before,omitempty"`
	Taken  bool           `json:"taken,omitempty"`
}

// String marshals Kept to JSON for storage in session settings.
func (k Kept) String() string {
	text, err := json.Marshal(k)
	if err != nil {
		return ""
	}
	return string(text)
}

// Read unmarshals a stored Kept override, returning false if empty, invalid, or missing values.
func Read(text string) (Kept, bool) {
	var k Kept
	if text == "" || json.Unmarshal([]byte(text), &k) != nil || len(k.Values) == 0 {
		return Kept{}, false
	}
	return k, true
}

// Take activates a pending --once override by capturing prior session values in Before and returning the updated session settings.
func (k Kept) Take(own map[string]any, once string) map[string]any {
	before := map[string]any{}
	for key := range k.Values {
		if value, held := own[key]; held {
			before[key] = value
		}
	}
	k.Before, k.Taken = before, true
	out := maps.Clone(k.Values)
	out[once] = k.String()
	return out
}

// Restore returns the session setting updates that revert a --once override and clear once.
func (k Kept) Restore(once string) map[string]any {
	out := map[string]any{once: nil}
	for key := range k.Values {
		out[key] = nil
		if value, held := k.Before[key]; held {
			out[key] = value
		}
	}
	return out
}
