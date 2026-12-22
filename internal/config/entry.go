package config

import "strings"

// EntryField resolves a dotted path inside a table to its declared field Setting, or returns false if undeclared.
func (s Setting) EntryField(path string) (Setting, bool) {
	if s.Entry == nil {
		return Setting{}, false
	}
	name, rest, ok := cutKey(path)
	if !ok || name == "" {
		return Setting{}, false
	}
	declared, key, ok := s.Entry.fieldAt(rest)
	if !ok {
		return Setting{}, false
	}
	declared.Key = s.Key + "." + escaped(name) + "." + key
	return declared, true
}

// fieldAt resolves a dotted path inside an entry, traversing field groups, to the declared field and its canonical key.
func (e *Entry) fieldAt(path string) (Setting, string, bool) {
	parts := splitKey(path)
	var key []string
	for _, part := range parts[:len(parts)-1] {
		head, group, ok := e.group(part)
		if !ok {
			return Setting{}, "", false
		}
		e, key = group, append(key, head)
	}
	field, ok := e.field(parts[len(parts)-1])
	if !ok {
		return Setting{}, "", false
	}
	return field, strings.Join(append(key, field.Key), "."), true
}

// Part resolves a dotted path inside a table setting to its declared Setting, supporting single-value entries, field groups, and nested tables.
func (s Setting) Part(path string) (Setting, bool) {
	name, rest, more := cutKey(path)
	if s.Entry == nil || name == "" {
		return Setting{}, false
	}
	part, single := s.Entry.single()
	if single {
		part.Key = s.Key + "." + escaped(name)
	} else {
		if !more {
			return Setting{}, false
		}
		// Match the first remaining path segment that resolves to a field across nested groups.
		entry, key := s.Entry, []string{}
		found := false
		for more {
			var head string
			head, rest, more = cutKey(rest)
			if field, ok := entry.field(head); ok {
				part, key, found = field, append(key, field.Key), true
				break
			}
			declared, group, ok := entry.group(head)
			if !ok {
				return Setting{}, false
			}
			entry, key = group, append(key, declared)
		}
		if !found {
			return Setting{}, false
		}
		part.Key = s.Key + "." + escaped(name) + "." + strings.Join(key, ".")
	}
	switch {
	case !more:
		return part, true
	case part.Kind() == Table:
		return part.Part(rest)
	}
	return Setting{}, false
}

// Needed returns the fields every entry of the table needs (Need) that item, the value of one entry or record, leaves blank: nothing,
// text of spaces only, or a list or a table with no item. A field with an empty Key stands for an entry that is one plain value, and a
// field of a group is read at its dotted key, each part matched without regard to letter case as the settings file reads it.
func (s Setting) Needed(item any) []Setting {
	if s.Entry == nil {
		return nil
	}
	var missing []Setting
	for _, field := range s.Entry.Fields {
		if !field.Need {
			continue
		}
		value := item
		if field.Key != "" {
			value = within(item, field.Key)
		}
		if unfilled(value) {
			missing = append(missing, field)
		}
	}
	return missing
}

// within returns the value entry holds at the dotted field key, each part matched without regard to letter case, or nil.
func within(entry any, key string) any {
	value := entry
	for part := range strings.SplitSeq(key, ".") {
		held, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		name, ok := pickIn(held, part, spelled)
		if !ok {
			return nil
		}
		value = held[name]
	}
	return value
}

// unfilled reports whether value holds nothing: nil, text of spaces only, or a list or table with no item.
func unfilled(value any) bool {
	switch held := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(held) == ""
	case []any:
		return len(held) == 0
	case []string:
		return len(held) == 0
	case map[string]any:
		return len(held) == 0
	}
	return false
}

// Things reports whether the table's entries have named fields stored under subkeys.
func (s Setting) Things() bool {
	if s.Entry == nil {
		return false
	}
	for _, field := range s.Entry.Fields {
		if field.Key != "" {
			return true
		}
	}
	return false
}
