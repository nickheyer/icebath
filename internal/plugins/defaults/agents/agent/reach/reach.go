package reach

import (
	"encoding/json"
	"errors"
	"maps"
)

// How far a pick of a model reaches: the session, the profile (its new sessions and this session), the person's next reply alone
const (
	Session = "session"
	Global  = "global"
	Once    = "once"
)

// Reach the words of /model ask for, the default where they name none: --once and --global together, and --once or --global with no model
// or provider to pick, are refused in alpha's words
func Of(global, session, once, target bool, fallback string) (string, error) {
	switch {
	case once && global:
		return "", errors.New("/model --once can't be combined with --global. Pick the model for the next reply or for the profile.")
	case once && !target:
		return "", errors.New("/model --once needs a model or a provider to use for the next reply.")
	case global && !target:
		return "", errors.New("/model --global needs a model or a provider to make the model of the profile.")
	case once:
		return Once, nil
	case session:
		return Session, nil
	case global:
		return Global, nil
	}
	return fallback, nil
}

// Reach of a pick that names none: the profile's where Save model switches is on, or where the profile has no model and no provider yet,
// so its first pick is the model of new sessions; else the session's
func Default(saves, unset bool) string {
	if saves || unset {
		return Global
	}
	return Session
}

// What a pick changes: the session's own settings, each key's value or nil to let it go, and the profile's settings, each key's value
type Change struct {
	Own     map[string]any
	Profile map[string]any
}

// What a pick of the values, the settings that hold a session to a model with its provider and effort, changes at its reach. In the chat
// they become the session's own; for the profile they become the profile's, and the session lets go of its own of the same keys so the
// chat takes them too; for the next reply they wait in the record of the key once, the session's own settings left as they are until that
// reply takes them up. Every pick but a pick for the next reply drops one waiting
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

// The record of a pick for the person's next reply: the session's own settings the reply takes up, and once it took them up what the
// session held of the same keys before, a key absent where it held none
type Kept struct {
	Values map[string]any `json:"values"`
	Before map[string]any `json:"before,omitempty"`
	Taken  bool           `json:"taken,omitempty"`
}

// The record as the session keeps it
func (k Kept) String() string {
	text, err := json.Marshal(k)
	if err != nil {
		return ""
	}
	return string(text)
}

// The record the session keeps, false for none or one that does not read
func Read(text string) (Kept, bool) {
	var k Kept
	if text == "" || json.Unmarshal([]byte(text), &k) != nil || len(k.Values) == 0 {
		return Kept{}, false
	}
	return k, true
}

// The person's next reply takes the pick up: the session's own settings to keep, the values of the pick and the record marked taken with
// what the session held of their keys before, from its own settings as they stand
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

// The session's own settings that put it back as it was before the reply took the pick up: each key it held as it held it, each it held
// none of let go of, and the record dropped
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
