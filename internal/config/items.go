package config

import (
	"slices"
	"strings"

	"github.com/spf13/cast"
)

// Item is one item of a list of text, as the source that decides the list holds it.
type Item struct {
	// Raw is the item as the source holds it, which a change of another item writes back unchanged.
	Raw any
	// Written is its text as a user wrote it, every ${NAME} kept. It is empty for an item that is no text.
	Written string
	// Used is what the item reads as for use, each as Get gives it: one text, several for a reference that comes to a list, and none
	// for an item that Get leaves out, such as a reference that stands for nothing.
	Used []string
}

// Is reports whether the item is the text, as written or as one of the texts it reads as for use.
func (i Item) Is(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	return strings.TrimSpace(i.Written) == text || slices.ContainsFunc(i.Used, func(used string) bool {
		return strings.TrimSpace(used) == text
	})
}

// Items returns each item of the list setting under the key, in the order that the source that decides it writes them.
// Each item pairs what Written shows of it with what Get reads it as, so no reader pairs those two lists by place.
// A list written as one text is one item for each of its parts. A text that holds a reference is one item, which reads as every part of
// what it comes to. A list that no source decides, or whose written value is not taken, is the items Get gives, each as it reads.
func (c *Config) Items(key string) []Item {
	used := texts(c.Get(key))
	asRead := func() []Item {
		out := make([]Item, len(used))
		for i, text := range used {
			out[i] = Item{Raw: text, Written: text, Used: []string{text}}
		}
		return out
	}
	_, setting, known := c.Setting(key)
	if !known || setting.Kind() != List {
		return asRead()
	}
	if _, records := setting.Default.([]any); records {
		return asRead()
	}
	if written, set, _ := c.judged(setting); !written || !set {
		return asRead()
	}
	// What one text of the item reads as, false for one that stands for nothing
	switch source, _ := c.Source(setting); source {
	case FromManaged:
		// A pin reads the administrator's .env first and otherwise the environment icebath started in
		return c.itemsFrom(setting, c.Deciding(setting), used, func(text string) (string, bool) {
			return cast.ToString(c.expand(text, c.pinLookup, pinPlace)), true
		})
	case FromEnvironment:
		// A variable is not expanded, and one that holds a reference sets nothing
		return c.itemsFrom(setting, c.Deciding(setting), used, func(text string) (string, bool) { return text, true })
	case FromFile:
		return c.ItemsOf(key, c.Deciding(setting))
	default:
		return asRead()
	}
}

// ItemsOf returns each item of a value of the list setting under the key as its file holds it, each with what it reads as when the file
// decides the list; held is what Edit hands its function, so a change is computed on the file's own list.
func (c *Config) ItemsOf(key string, held any) []Item {
	if held == nil {
		return nil
	}
	_, setting, known := c.Setting(key)
	if !known || setting.Kind() != List {
		return nil
	}
	if _, records := setting.Default.([]any); records {
		return nil
	}
	var used []string
	if text, isText := held.(string); isText {
		if !c.dangling(setting, text) {
			expanded := c.expandedAt(setting.Key, text)
			if taken, ok := setting.taken(expanded, false); ok {
				used = texts(taken)
			}
		}
	} else {
		list, _ := setting.plain(held).([]any)
		expanded := c.expandedAt(setting.Key, c.danglingDropped(setting, list))
		if taken, ok := setting.taken(expanded, false); ok {
			used = texts(taken)
		}
	}
	expand := func(text string) (string, bool) {
		if c.dangling(setting, text) {
			return "", false
		}
		return cast.ToString(c.expandedAt(setting.Key, text)), true
	}
	return c.itemsFrom(setting, held, used, expand)
}

func (c *Config) itemsFrom(setting Setting, raw any, used []string, expand func(string) (string, bool)) []Item {
	// The texts Get gives of what an item reads as, in the order it reads them
	kept := func(candidates ...string) []string {
		var out []string
		for _, text := range candidates {
			if slices.Contains(used, text) && !slices.Contains(out, text) {
				out = append(out, text)
			}
		}
		return out
	}
	if text, isText := raw.(string); isText {
		trimmed := strings.TrimSpace(text)
		if Referencing(trimmed) {
			came, ok := expand(trimmed)
			if !ok {
				return []Item{{Raw: text, Written: text}}
			}
			parts, _ := setting.Split.items(strings.TrimSpace(came))
			return []Item{{Raw: text, Written: text, Used: kept(texts(parts)...)}}
		}
		parts, _ := setting.Split.items(trimmed)
		out := make([]Item, 0, len(parts))
		for _, part := range parts {
			out = append(out, c.item(part, expand, kept))
		}
		return out
	}
	list, _ := setting.plain(raw).([]any)
	out := make([]Item, 0, len(list))
	for _, each := range list {
		out = append(out, c.item(each, expand, kept))
	}
	return out
}

// Replaced returns the items of the list setting under the key as the source holds them, with each item written as old put in its place as
// the text with, or taken out for an empty with. Every other item is kept as it is held, a reference left for its variable to change. The
// text with is put in no place where another item is written as it already. It reports whether any item was written as old.
func (c *Config) Replaced(key, old, with string) ([]any, bool) {
	old, with = strings.TrimSpace(old), strings.TrimSpace(with)
	held := c.Items(key)
	written := func(text string) func(Item) bool {
		return func(item Item) bool { return strings.TrimSpace(item.Written) == text }
	}
	if old == "" || !slices.ContainsFunc(held, written(old)) {
		return nil, false
	}
	kept := []any{}
	placed := with == "" || slices.ContainsFunc(held, written(with))
	for _, item := range held {
		switch {
		case !written(old)(item):
			kept = append(kept, item.Raw)
		case !placed:
			kept, placed = append(kept, with), true
		}
	}
	return kept, true
}

// item returns one item of a list as its source holds it, with what it reads as by expand among the texts kept.
func (c *Config) item(raw any, expand func(string) (string, bool), kept func(...string) []string) Item {
	text, isText := raw.(string)
	if !isText {
		return Item{Raw: raw}
	}
	item := Item{Raw: raw, Written: text}
	if used, ok := expand(text); ok {
		item.Used = kept(used)
	}
	return item
}

// texts returns the text items of a list value, leaving out each item that is no text.
func texts(value any) []string {
	switch list := value.(type) {
	case []string:
		return slices.Clone(list)
	case []any:
		out := make([]string, 0, len(list))
		for _, each := range list {
			if text, ok := each.(string); ok {
				out = append(out, text)
			}
		}
		return out
	case string:
		return []string{list}
	}
	return nil
}
