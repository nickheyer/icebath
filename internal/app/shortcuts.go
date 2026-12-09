package app

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cast"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// Refused is a saved shortcut that the app key map refuses, with the reason in a sentence for the user
type Refused struct {
	Action string
	Chords []string
	Why    string
}

// Shortcuts returns the app key map with the saved settings applied: the kit actions at their default keys with the saved shortcuts over
// them, the saved shortcuts that the key map refuses, and the number of saved shortcuts that differ from their defaults. It does not
// check a saved shortcut for an action that only a screen provides, because the screens belong to the window. It returns an error when
// the saved shortcuts cannot be read at all
func Shortcuts(cfg *config.Config) (*keys.Map, []Refused, int, error) {
	bound := keys.Default()
	held := cfg.Get(appconfig.Keys)
	if held == nil {
		return bound, nil, 0, nil
	}
	saved, err := cast.ToStringMapE(held)
	if err != nil {
		return bound, nil, 0, fmt.Errorf("the saved shortcuts are not a table of actions and their keys: %w", err)
	}
	var refused []Refused
	changed := 0
	ids := make([]string, 0, len(saved))
	for id := range saved {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	wanted := map[string][]string{}
	for _, id := range ids {
		var chords []string
		if saved[id] != nil {
			if chords, err = cast.ToStringSliceE(saved[id]); err != nil {
				refused = append(refused, Refused{Action: id, Why: "Its keys are not a list of keys."})
				continue
			}
		}
		if _, known := bound.Action(id); !known {
			changed++
			continue
		}
		wanted[id] = chords
		// Every saved action releases its default keys first, so two actions that swap keys both get them
		bound.Unbind(id)
	}
	for _, id := range ids {
		chords, ok := wanted[id]
		if !ok {
			continue
		}
		if err := bound.Set(id, chords); err != nil {
			refused = append(refused, Refused{Action: id, Chords: chords, Why: refusal(err)})
			// When the key map refuses the saved keys for an action, the app leaves that action on its default keys, as far as they are free
			bound.Reset(id)
			continue
		}
		if !bound.AtDefault(id) {
			changed++
		}
	}
	return bound, refused, changed, nil
}

// refusal returns why the key map refused a shortcut, as a sentence for the user
func refusal(err error) string {
	why := strings.TrimSpace(strings.TrimPrefix(err.Error(), "keys: "))
	if why == "" {
		return ""
	}
	return strings.ToUpper(why[:1]) + strings.TrimSuffix(why[1:], ".") + "."
}
