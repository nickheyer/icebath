package config

import (
	"slices"
	"strings"

	"github.com/spf13/cast"
)

// Item represents one element of a string list setting, pairing raw source text with resolved values.
type Item struct {
	// Raw is the element as stored by the deciding source, preserved on writes to other elements.
	Raw any
	// Written is the raw string with ${NAME} references preserved, or "" for non-string elements.
	Written string
	// Used is the resolved list of values for runtime use, or empty if unresolved or dropped.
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

// Items returns each item of the list setting at key in file order, pairing raw written text with resolved values.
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
	// Expand each item text, returning false for unresolved references.
	switch source, _ := c.Source(setting); source {
	case FromManaged:
		// Managed pins expand against the administrator .env and launch environment.
		return c.itemsFrom(setting, c.Deciding(setting), used, func(text string) (string, bool) {
			return cast.ToString(c.expand(text, c.pinLookup, pinPlace)), true
		})
	case FromEnvironment:
		// Environment variables are not expanded, so references inside them are invalid.
		return c.itemsFrom(setting, c.Deciding(setting), used, func(text string) (string, bool) { return text, true })
	case FromFile:
		return c.ItemsOf(key, c.Deciding(setting))
	default:
		return asRead()
	}
}

// ItemsOf returns list items from held (as passed to Edit), paired with their resolved values.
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
	// kept filters candidates to resolved values present in used, preserving order and deduplicating.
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

// Replaced returns list items for key with old replaced by with (or removed if with is empty), preserving other items and references.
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

// item pairs a raw list item with its resolved values from expand.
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

// texts returns string elements from a list value, skipping non-string entries.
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
