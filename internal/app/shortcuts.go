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

// A saved shortcut the keys of this app refuse, and why in a sentence a person reads
type Refused struct {
	Action string
	Chords []string
	Why    string
}

// The keys of this app as the settings leave them: the kit's actions at their default keys with the saved shortcuts over them, the saved
// shortcuts the keys refuse, and how many saved ones differ from their defaults. A saved shortcut of an action only a screen brings is not
// judged here, as the screens are the window's; one that can't be read at all is the error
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
		// Every saved action lets go of its default keys first, so two that trade keys both take them
		bound.Unbind(id)
	}
	for _, id := range ids {
		chords, ok := wanted[id]
		if !ok {
			continue
		}
		if err := bound.Set(id, chords); err != nil {
			refused = append(refused, Refused{Action: id, Chords: chords, Why: refusal(err)})
			// The app leaves an action whose saved keys it refuses on its default keys, as far as they are free
			bound.Reset(id)
			continue
		}
		if !bound.AtDefault(id) {
			changed++
		}
	}
	return bound, refused, changed, nil
}

// Why the keys refused a shortcut, as a sentence a person reads
func refusal(err error) string {
	why := strings.TrimSpace(strings.TrimPrefix(err.Error(), "keys: "))
	if why == "" {
		return ""
	}
	return strings.ToUpper(why[:1]) + strings.TrimSuffix(why[1:], ".") + "."
}
