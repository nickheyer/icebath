package config

import "strings"

// The declared field of one entry of the table that a path inside the table names, the entry's name then the field's key, as a setting of
// its own keyed by the table's key, the entry's name as the path spells it and the field's key as declared. false for a table whose entries
// declare no named fields, or a path that names none of them. A field of a group of the entry's fields is named by the group's name then
// the field's key, such as github.oauth.client_id
func (s Setting) EntryField(path string) (Setting, bool) {
	if s.Entry == nil {
		return Setting{}, false
	}
	name, rest, ok := strings.Cut(path, ".")
	if !ok || name == "" {
		return Setting{}, false
	}
	declared, key, ok := s.Entry.fieldAt(rest)
	if !ok {
		return Setting{}, false
	}
	declared.Key = s.Key + "." + name + "." + key
	return declared, true
}

// The declared field a dotted path inside one entry names, through the groups of the entry's fields, with its key as declared, the names of
// its groups before it. false for a path that names no field
func (e *Entry) fieldAt(path string) (Setting, string, bool) {
	parts := strings.Split(path, ".")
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

// The setting that the table declares for the part of its value a path inside it names, keyed by the table's key and the path, the names of
// entries as the path spells them and the keys of fields as declared: the value of an entry that is one value, a declared field of an entry
// of named fields, a field of a group of them, or such a part of a table one of those is. false for a path the table declares nothing for
func (s Setting) Part(path string) (Setting, bool) {
	name, rest, more := strings.Cut(path, ".")
	if s.Entry == nil || name == "" {
		return Setting{}, false
	}
	part, single := s.Entry.single()
	if single {
		part.Key = s.Key + "." + name
	} else {
		if !more {
			return Setting{}, false
		}
		// The field is the first remaining part that matches a field, walking through the groups on the way
		entry, key := s.Entry, []string{}
		found := false
		for more {
			var head string
			head, rest, more = strings.Cut(rest, ".")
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
		part.Key = s.Key + "." + name + "." + strings.Join(key, ".")
	}
	switch {
	case !more:
		return part, true
	case part.Kind() == Table:
		return part.Part(rest)
	}
	return Setting{}, false
}

// Whether the entries of the table are things of several named fields, each of which is kept under its own key below the entry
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
