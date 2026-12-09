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

// fileHead is the comment block at the top of a keymap file
const fileHead = "# icebath key bindings: each action and its keys, grouped by context. Change the keys in the brackets, then\n" +
	"# save and close the file. Write keys as ctrl+x, alt+enter, shift+tab, f5 or a letter. Write [] to leave an action\n" +
	"# without keys. An action that the file does not list keeps its current keys.\n"

// File returns the keymap as a file that the user edits and keeps. Each action sits under its context heading with its keys in brackets,
// and a comment beside the keys says what the action does and lists its default keys. When changed is true, File lists only the actions
// with keys that differ from their defaults, for sharing a keymap with another computer.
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

// said returns the comment text beside the action keys: what the action does and its default keys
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

// Read applies a keymap file in the File format, written by File or edited by the user. Each listed action gets exactly the listed keys,
// and every other action keeps its keys. Read returns the number of actions with changed keys. The change is all or nothing: when the
// file cannot be parsed, lists an unknown action, or gives an action keys that Set rejects, Read changes nothing and returns an error
// that lists every problem.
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
	// The listed actions release their keys first, so a key that moves between two listed actions is free for its new action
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
