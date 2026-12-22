package config

import (
	"context"
	"strings"
)

// Picker lists the choices for one picker kind. The feature or plugin that owns the kind supplies it from its server facet.
type Picker struct {
	// Kind is the name settings carry in Picks, before any ":" and the parameter after it
	Kind string
	// Custom accepts a typed value that is not among the choices
	Custom bool
	// Search marks a list long enough that a client offers a search box
	Search bool
	// Local marks choices found on the server's computer, which a client on another computer looks up for itself
	Local bool
	// Sole makes the owner's choices the whole list, leaving out the options the setting declares, for a kind whose valid choices
	// depend on something only the owner can read
	Sole bool
	// Choices lists the choices for one question, or is nil to list the options and names the setting declares
	Choices func(ctx context.Context, cfg *Config, asked PickerQuery) (PickerResult, error)
	// Beside returns the keys of the other settings a choice sets together with the setting at key, such as the model and the account a
	// provider choice brings, or nil when the kind sets no other keys. A client saves, resets and shows them with that setting.
	Beside func(key string) []string
}

// PickerQuery is one question put to a picker.
type PickerQuery struct {
	// Key is the setting or table entry field being edited, empty when a client asks by kind alone
	Key string
	// Setting is the declaration behind Key, zero when Key is empty or names nothing declared
	Setting Setting
	// Param is the text after ":" in Picks
	Param string
}

// PickerOption is one choice a picker lists.
type PickerOption struct {
	Value string
	Title string
	About string
	// Group is the heading the choice sits under, or empty
	Group string
	// Badge is a short label beside the title, or empty
	Badge string
	// Unavailable marks a choice that is listed but cannot be used yet
	Unavailable bool
	// Sets holds, for a choice of a picker that sets other settings beside its own (Picker.Beside), the value each of those keys takes
	// with this choice, such as the provider a model belongs to. Nil when the choice sets nothing else.
	Sets map[string]any
}

// PickerResult is a picker's answer to one question.
type PickerResult struct {
	Options []PickerOption
	// Note explains a list that could not be read in full, or is empty
	Note string
}

// SplitPicks separates a Picks string into the picker kind and the parameter after the first ":".
func SplitPicks(picks string) (kind, param string) {
	kind, param, _ = strings.Cut(strings.TrimSpace(picks), ":")
	return strings.TrimSpace(kind), strings.TrimSpace(param)
}

// Declared lists the options a setting declares, and failing those its names, each as a picker choice. The second result reports
// whether the setting restricts values to its options.
func (s Setting) Declared(cfg *Config) ([]PickerOption, bool) {
	bound := s.of(cfg)
	var listed []Option
	switch {
	case bound.Options != nil:
		listed = bound.Options()
	case bound.Names != nil:
		listed = bound.Names()
	}
	out := make([]PickerOption, len(listed))
	for i, option := range listed {
		out[i] = PickerOption{Value: option.Value, Title: option.Title, About: option.About, Group: option.Group}
	}
	return out, bound.Options != nil
}
