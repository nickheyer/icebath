package keys

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// What a keymap file says of itself at its top
const fileHead = "# The keys of icebath: each action with the keys that run it, under where it works. Change the keys in the brackets, then\n" +
	"# save and close the file. Write keys as ctrl+x, alt+enter, shift+tab, f5 or a letter; [] leaves an action without keys. An action\n" +
	"# the file does not list keeps the keys it has.\n"

// The keymap as a file a person edits and keeps: each action under the place it works, with its keys in brackets and, in a comment beside
// them, what it does and its default keys. Only the actions whose keys differ from their defaults when changed is true, as a keymap is
// shared with another computer
func (m *Map) File(changed bool) []byte {
	var b strings.Builder
	b.WriteString(fileHead)
	for _, context := range m.Contexts() {
		heading := false
		for _, a := range m.actions {
			if a.Context != context || changed && m.AtDefault(a.ID) {
				continue
			}
			if !heading {
				fmt.Fprintf(&b, "\n# %s\n", cmp.Or(ContextDocs[context], context))
				heading = true
			}
			id, _ := json.Marshal(a.ID)
			chords, _ := json.Marshal(append([]string{}, m.Keys(a.ID)...))
			fmt.Fprintf(&b, "%s: %s  # %s\n", id, chords, said(a))
		}
	}
	return []byte(b.String())
}

// What the comment beside an action's keys says: what it does and the keys it has by default
func said(a Action) string {
	what := cmp.Or(a.Doc, a.Label, a.ID)
	if len(a.Default) == 0 {
		return what + ". No keys by default."
	}
	formatted := make([]string, len(a.Default))
	for i, chord := range a.Default {
		formatted[i] = Format(chord)
	}
	return what + ". By default " + strings.Join(formatted, ", ") + "."
}

// Takes the keys a keymap file gives the actions it lists, as File writes it or a person edited it: each of them has the keys listed and no
// others, and every other action keeps its own; the count of the actions whose keys changed. All or nothing: a file that does not read, names
// an action there is none of, or gives an action keys it can't take changes nothing, and the error says each of what is wrong
func (m *Map) Read(file []byte) (int, error) {
	var listed map[string][]string
	if err := yaml.Unmarshal(file, &listed); err != nil {
		return 0, fmt.Errorf("keys: the file is not a keymap: %w", err)
	}
	ids := make([]string, 0, len(listed))
	for id := range listed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var errs []error
	for _, id := range ids {
		if _, ok := m.Action(id); !ok {
			errs = append(errs, fmt.Errorf("keys: there is no action %s", id))
		}
	}
	if len(errs) > 0 {
		return 0, errors.Join(errs...)
	}
	// The actions listed let go of their keys first, so keys moved from one to another among them are free for the one they go to
	before := make(map[string][]string, len(ids))
	for _, id := range ids {
		before[id] = m.Keys(id)
		m.bind(id, nil)
	}
	changed := 0
	for _, id := range ids {
		if err := m.Set(id, listed[id]); err != nil {
			errs = append(errs, fmt.Errorf("keys: %s: %s", id, strings.TrimPrefix(err.Error(), "keys: ")))
			continue
		}
		if !slices.Equal(before[id], m.Keys(id)) {
			changed++
		}
	}
	if len(errs) > 0 {
		for _, id := range ids {
			m.bind(id, before[id])
		}
		m.changed()
		return 0, errors.Join(errs...)
	}
	return changed, nil
}
