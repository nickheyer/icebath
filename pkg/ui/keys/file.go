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

// fileHead is the header comment written to exported keymap files.
const fileHead = "# icebath key bindings, grouped by context. Edit the keys in brackets, then save and close.\n" +
	"# Write keys as ctrl+x, alt+enter, shift+tab, f5, or a letter. Use [] to unbind an action.\n" +
	"# Omitted actions keep their current bindings.\n"

// File serializes the keymap as a user-editable YAML file; if changed is true, only non-default bindings are included.
func (m *Map) File(changed bool) []byte {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var b strings.Builder
	b.WriteString(fileHead)
	for _, context := range m.contexts {
		heading := false
		for _, a := range m.actions {
			if a.Context != context || changed && m.atDefaultLocked(a.ID) {
				continue
			}
			if !heading {
				fmt.Fprintf(&b, "\n# %s\n", cmp.Or(ContextDoc(context), context))
				heading = true
			}
			id, _ := json.Marshal(a.ID)
			chords, _ := json.Marshal(append([]string{}, m.keysLocked(a.ID)...))
			fmt.Fprintf(&b, "%s: %s  # %s\n", id, chords, said(a))
		}
	}
	return []byte(b.String())
}

// said formats the inline comment describing an action and its default keys.
func said(a Action) string {
	what := cmp.Or(a.Doc, a.Label, a.ID)
	if len(a.Default) == 0 {
		return what + ". Unbound by default."
	}
	formatted := make([]string, len(a.Default))
	for i, chord := range a.Default {
		formatted[i] = Format(chord)
	}
	return what + ". Default: " + strings.Join(formatted, ", ") + "."
}

// Read atomically applies bindings from an edited keymap file, returning the changed count or joining all validation errors.
func (m *Map) Read(file []byte) (int, error) {
	var listed map[string][]string
	if err := yaml.Unmarshal(file, &listed); err != nil {
		return 0, fmt.Errorf("keys: invalid keymap file: %w", err)
	}
	ids := make([]string, 0, len(listed))
	for id := range listed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	m.mu.Lock()
	defer m.mu.Unlock()
	var errs []error
	for _, id := range ids {
		if _, ok := m.actionLocked(id); !ok {
			errs = append(errs, fmt.Errorf("keys: unknown action %s", id))
		}
	}
	if len(errs) > 0 {
		return 0, errors.Join(errs...)
	}
	if m.binds == nil {
		m.binds = map[string][]string{}
	}
	// A listed action's Refuse predicate may ask this map for displays while m.mu is locked, and reads the ones from before the file
	// is applied, so they are published before anything is unbound.
	if slices.ContainsFunc(ids, func(id string) bool {
		a, _ := m.actionLocked(id)
		return a.Refuse != nil
	}) {
		m.shownLocked()
	}
	// Unbind listed actions first so swapped keys do not conflict.
	before := make(map[string][]string, len(ids))
	for _, id := range ids {
		before[id] = m.keysLocked(id)
		m.binds[id] = nil
	}
	m.rebuildLocked()
	changed := 0
	for _, id := range ids {
		if err := m.setLocked(id, listed[id]); err != nil {
			errs = append(errs, fmt.Errorf("keys: %s: %s", id, strings.TrimPrefix(err.Error(), "keys: ")))
			continue
		}
		m.rebuildLocked()
		if !slices.Equal(before[id], m.keysLocked(id)) {
			changed++
		}
	}
	if len(errs) > 0 {
		for _, id := range ids {
			m.binds[id] = before[id]
		}
		m.changedLocked()
		return 0, errors.Join(errs...)
	}
	m.refused = slices.DeleteFunc(m.refused, func(r Refusal) bool { return slices.Contains(ids, r.Action) })
	m.changedLocked()
	return changed, nil
}
