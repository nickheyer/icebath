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

// Refused describes a configured keybinding that failed validation.
type Refused struct {
	Action string
	Chords []string
	Why    string
}

// Shortcuts builds the app keymap by applying configured shortcuts over defaults, returning rejected bindings and the override count.
// Screen-local actions are skipped here and validated when screens attach.
func Shortcuts(cfg *config.Config) (*keys.Map, []Refused, int, error) {
	bound := keys.Default()
	held := cfg.Get(appconfig.Keys)
	if held == nil {
		return bound, nil, 0, nil
	}
	saved, err := cast.ToStringMapE(held)
	if err != nil {
		return bound, nil, 0, fmt.Errorf("saved shortcuts must be a map of actions to key lists: %w", err)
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
				refused = append(refused, Refused{Action: id, Why: "Shortcut value must be a list of key chords."})
				continue
			}
		}
		if _, known := bound.Action(id); !known {
			changed++
			continue
		}
		wanted[id] = chords
		// Unbind all overridden actions first so swapped bindings do not conflict.
		bound.Unbind(id)
	}
	for _, id := range ids {
		chords, ok := wanted[id]
		if !ok {
			continue
		}
		if err := bound.Set(id, chords); err != nil {
			refused = append(refused, Refused{Action: id, Chords: chords, Why: refusal(err)})
			// Restore the action's default binding if the configured chords were rejected.
			bound.Reset(id)
			continue
		}
		if !bound.AtDefault(id) {
			changed++
		}
	}
	return bound, refused, changed, nil
}

// refusal formats a keymap validation error as a capitalized sentence.
func refusal(err error) string {
	why := strings.TrimSpace(strings.TrimPrefix(err.Error(), "keys: "))
	if why == "" {
		return ""
	}
	return strings.ToUpper(why[:1]) + strings.TrimSuffix(why[1:], ".") + "."
}
