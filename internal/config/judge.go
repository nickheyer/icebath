package config

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// judge applies config validation and fallback rules across all sources and kinds:
//
//  1. Precedence: managed pin, environment variable, session layer, profile file, shared file. Null and blank env vars are ignored.
//  2. Unset settings, unresolved references, and invalid values fall back to the default.
//  3. Invalid numbers, durations, and toggles fall back to defaults. Clamp numbers clamp to bounds. Toggles accept boolean words
//     (on/yes/true/1, etc.). Unlimited numbers and durations map negative values and unlimited keywords (none, unlimited, inf, ∞) to 0.
//  4. Blank strings fall back to defaults unless Empty is set.
//  5. Non-blank text and choices keep their written value even if invalid (marking the row invalid). Choices normalize case and trim spaces.
//  6. Unusable path shapes fall back to defaults.
//  7. Lists filter out non-strings, unusable paths, and unresolved references item by item. Single-string lists parse JSON arrays or use Split.
//  8. Bare numbers count in the setting's unit. Values with unit suffixes (50%, 2 GiB) convert automatically.
//  9. Invalid reports whether the deciding source had any value rejected or clamped.
// 10. Readers that cannot fall back to defaults check Unusable and fail closed.

// plain normalizes a written value for the setting's kind before validation.
func (s Setting) plain(value any) any {
	if s.limitless(value) {
		return s.Zeroed()
	}
	text, isText := value.(string)
	trimmed := strings.TrimFunc(text, strs.Space)
	switch s.Kind() {
	case Choice:
		if isText {
			if option, ok := s.optionSpelled(text); ok {
				return option
			}
		}
	case Toggle:
		if isText {
			if on, ok := toggleWord(strings.ToLower(trimmed)); ok {
				return on
			}
			return value
		}
		if n, ok := numeric(value); ok && (n == 0 || n == 1) {
			return n == 1
		}
	case Number:
		if isText && trimmed != "" {
			if typed, err := Typed(trimmed, s.Counts, 0, ""); err == nil {
				return typed
			}
		}
		// Normalize integer and float widths from session layers.
		switch held := reflect.ValueOf(value); held.Kind() {
		case reflect.Int8, reflect.Int16, reflect.Int32:
			return int(held.Int())
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			if n := held.Uint(); n <= math.MaxInt {
				return int(n)
			}
		case reflect.Float32:
			return held.Float()
		}
	case List:
		if isText && trimmed != "" {
			if items, ok := s.Split.items(trimmed); ok {
				return items
			}
			return value
		}
		// Normalize typed slices from session layers.
		if _, plain := value.([]any); !plain && !isText && value != nil {
			if held := reflect.ValueOf(value); held.Kind() == reflect.Slice {
				items := make([]any, held.Len())
				for i := range items {
					items[i] = held.Index(i).Interface()
				}
				return items
			}
		}
	case Table:
		if isText && strings.HasPrefix(trimmed, "{") {
			var named map[string]any
			if json.Unmarshal([]byte(trimmed), &named) == nil {
				return named
			}
		}
	}
	return value
}

// limitlessWords lists case-insensitive keywords representing zero/unlimited for Unlimited settings.
var limitlessWords = []string{"none", "null", "unlimited", "infinite", "infinity", "inf", "∞"}

// limitless reports whether value represents unlimited (negative number/duration, infinity such as YAML's .inf, or a keyword in
// limitlessWords).
func (s Setting) limitless(value any) bool {
	if !s.Unlimited {
		return false
	}
	text, isText := value.(string)
	if isText {
		text = strings.TrimFunc(text, strs.Space)
		if slices.Contains(limitlessWords, strings.ToLower(text)) {
			return true
		}
		if text == "" || Referencing(text) {
			return false
		}
	}
	switch s.Kind() {
	case Number:
		if isText {
			typed, err := Typed(text, s.Counts, 0, "")
			if err != nil {
				return false
			}
			value = typed
		}
		if n, ok := numeric(value); ok {
			// Infinity is one of the words for no limit, so YAML's .inf says the same.
			return n < 0 || math.IsInf(n, 1)
		}
		// Handle alternate numeric widths from session layers.
		switch held := reflect.ValueOf(value); {
		case held.CanInt():
			return held.Int() < 0
		case held.CanFloat():
			return held.Float() < 0 || math.IsInf(held.Float(), 1)
		}
	case Duration:
		if isText {
			value = text
		}
		// YAML's .inf is no limit on a duration as on a number, where Length would clamp it to the longest duration and refuse it.
		if n, ok := numeric(value); ok && math.IsInf(n, 1) {
			return true
		}
		length, ok := Length(value, s.unit())
		return ok && length < 0
	}
	return false
}

// optionSpelled matches text against s.Options, or against s.Names on a setting that Respells (exact match first, then trimmed
// case-insensitive match).
func (s Setting) optionSpelled(text string) (string, bool) {
	listed := s.Options
	if listed == nil && s.Respells {
		listed = s.Names
	}
	if listed == nil {
		return "", false
	}
	options := listed()
	if slices.ContainsFunc(options, func(option Option) bool { return option.Value == text }) {
		return text, true
	}
	trimmed := strings.TrimFunc(text, strs.Space)
	for _, option := range options {
		if strings.EqualFold(option.Value, trimmed) {
			return option.Value, true
		}
	}
	return "", false
}

// Split controls how a single-string list value is split when it is not a JSON array.
type Split int

const (
	// SplitWords splits on commas, spaces, and newlines.
	SplitWords Split = iota
	// SplitLines treats each non-blank line as one item.
	SplitLines
	// SplitArgs splits using shell quoting rules.
	SplitArgs
	// SplitCommas splits on commas and newlines while preserving internal spaces.
	SplitCommas
)

// SplitNames lists the external configuration names corresponding to Split modes.
var SplitNames = []string{"words", "names", "lines", "arguments"}

// SplitNamed maps a SplitNames keyword (case-insensitive) to its Split mode, defaulting to SplitWords.
func SplitNamed(word string) (Split, bool) {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "", "words":
		return SplitWords, true
	case "names":
		return SplitCommas, true
	case "lines":
		return SplitLines, true
	case "arguments":
		return SplitArgs, true
	}
	return SplitWords, false
}

// Listed parses a single-string list value using JSON or s.Split.
func (s Setting) Listed(text string) ([]any, bool) {
	return s.Split.items(strings.TrimSpace(text))
}

// said describes the list splitting behavior for example config templates.
func (s Split) said() string {
	switch s {
	case SplitLines:
		return "each line is one item"
	case SplitArgs:
		return "its items are split the way a shell splits the words of a command"
	case SplitCommas:
		return "its items are split at commas and new lines"
	}
	return "its items are split at commas and spaces"
}

// items parses a trimmed string into list items (JSON array if starting with '[', otherwise using s).
func (s Split) items(text string) ([]any, bool) {
	if strings.HasPrefix(text, "[") {
		var items []any
		if json.Unmarshal([]byte(text), &items) != nil {
			return nil, false
		}
		return items, true
	}
	var parts []string
	switch s {
	case SplitLines:
		for line := range strings.Lines(text) {
			if line = strings.TrimSpace(line); line != "" {
				parts = append(parts, line)
			}
		}
	case SplitArgs:
		words, err := strs.Shell(text)
		if err != nil {
			// Keep text with an unclosed quote as a single item.
			words = []string{text}
		}
		parts = words
	case SplitCommas:
		for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
			if part = strings.TrimSpace(part); part != "" {
				parts = append(parts, part)
			}
		}
	default:
		parts = strings.FieldsFunc(text, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	}
	items := make([]any, len(parts))
	for i, part := range parts {
		items[i] = part
	}
	return items, true
}

// judge validates a written value (after reference expansion), returning the accepted value, whether it set the setting, and whether the full value was accepted.
// When written is true, reference strings are preserved verbatim for display.
func (s Setting) judge(value any, written bool) (out any, set, whole bool) {
	if value == nil {
		return nil, false, true
	}
	text, isText := value.(string)
	if isText && written && Referencing(text) {
		return value, true, true
	}
	// Reject blank strings (when not Empty) and unexpanded references unless Supplies is set.
	if isText && (s.blankUnset(text) || Referencing(text) && s.Supplies == nil) {
		return nil, false, false
	}
	value = s.plain(value)
	switch s.Kind() {
	case List:
		if items, ok := value.([]any); ok {
			return s.judgeList(items, written)
		}
		return nil, false, false
	case Text, Choice:
		switch scalar := value.(type) {
		case string:
			text = scalar
		case int, int64, float64, bool:
			text = fmt.Sprint(scalar)
		default:
			return nil, false, false
		}
		if s.pathsUnusable(text) {
			return nil, false, false
		}
		blank := s.Empty && strings.TrimSpace(text) == ""
		return text, true, blank || s.option(text) && s.started(text) == nil
	case Table:
		// Accept any map type from session layers.
		if _, named := value.(map[string]any); named || reflect.ValueOf(value).Kind() == reflect.Map {
			return value, true, true
		}
		return nil, false, false
	}
	checked, err := s.checked(value, written)
	if err != nil {
		if bound, ok := s.clamped(value); ok {
			return bound, true, false
		}
		return nil, false, false
	}
	return checked, true, true
}

// clamped clamps an out-of-range Clamp number to its nearest bound, returning false for non-integers on integer settings.
func (s Setting) clamped(value any) (any, bool) {
	n, ok := numeric(value)
	if !s.Clamp || s.Kind() != Number || !ok {
		return nil, false
	}
	if _, fraction := s.Default.(float64); !fraction && n != math.Trunc(n) {
		return nil, false
	}
	switch {
	case s.Least != nil && n < *s.Least:
		n = *s.Least
	case s.Most != nil && n > *s.Most:
		n = *s.Most
	default:
		return nil, false
	}
	bound, err := s.checked(n, false)
	return bound, err == nil
}

// judgeList validates list items individually, dropping invalid items and marking non-option items as partial.
func (s Setting) judgeList(items []any, written bool) (out any, set, whole bool) {
	// Record lists keep their structured entries intact.
	if _, records := s.Default.([]any); records {
		if _, err := s.checked(items, written); err != nil {
			return nil, false, false
		}
		return items, true, true
	}
	kept, whole := make([]any, 0, len(items)), true
	for _, item := range items {
		text, isText := item.(string)
		switch {
		case isText && written && Referencing(text):
			kept = append(kept, item)
		case !isText, Referencing(text) && s.Supplies == nil, s.Path != nil && (strings.TrimSpace(text) == "" || s.pathUnusable(text)):
			whole = false
		case slices.Contains(kept, item):
		default:
			whole = whole && s.option(text)
			kept = append(kept, item)
		}
	}
	return kept, true, whole
}

// taken returns the accepted value from value and whether the setting accepted a value.
func (s Setting) taken(value any, written bool) (any, bool) {
	out, set, _ := s.judge(value, written)
	return out, set
}

// Taken validates an expanded value using the same rules as config readers.
func (s Setting) Taken(value any) (out any, set, whole bool) {
	return s.judge(value, false)
}

// EnvTaken validates text, the value of variable, one of the setting's Env, as readers take it. Nothing expands an environment variable,
// so a ${NAME} reference in one is refused, except in a launch variable (LaunchOnly) of a text setting, which is taken as written: a
// password the server is started with may hold any characters.
func (s Setting) EnvTaken(variable, text string) (out any, set, whole bool) {
	if !Referencing(text) {
		return s.judge(text, false)
	}
	if LaunchOnly(variable) && s.Kind() == Text {
		return text, true, true
	}
	return nil, false, false
}

// judged validates the highest-priority source for setting, reporting whether it is written, accepted, and fully valid.
func (c *Config) judged(setting Setting) (written, set, whole bool) {
	look := c.planner()
	read := reading{look: look, path: look.path(setting.Key)}
	if pin, pinned := c.pinnedAt(read.path); pinned {
		// Partial table pins merge keys into the table rather than replacing the whole value.
		if _, partial := pin.(map[string]any); !partial || setting.Kind() != Table {
			_, set, whole = setting.judge(read.canon(pin), false)
			return true, set, whole
		}
	}
	for _, variable := range setting.Env {
		if text := c.Getenv(variable); strings.TrimSpace(text) != "" {
			// Env vars are not expanded, so raw references are invalid but in a launch variable of a text setting.
			_, set, whole = setting.EnvTaken(variable, text)
			return true, set, whole
		}
	}
	stored := c.stored(read.path)
	if stored == nil {
		return false, false, true
	}
	if text, isText := stored.(string); isText && c.dangling(setting, text) {
		return true, false, false
	}
	_, set, whole = setting.judge(c.expandedAt(setting.Key, read.canon(stored)), false)
	return true, set, whole
}
