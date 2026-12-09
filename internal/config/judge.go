package config

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The one rule for reading a setting, which every source and every kind passes through in judge:
//
//  1. The first source that writes the setting decides it: the administrator's pin, then a variable, then the session, then the profile's
//     file, then the shared file. Null and a blank variable write nothing.
//  2. A setting that no source decides reads its default. That is the same value whatever the reason: nothing written, a reference to a
//     variable that is not set, or a written value that the setting can't take.
//  3. A number, a length or a toggle that the setting can't take reads the default: text that spells none, and a value outside its
//     bounds. Nothing is brought inside a bound but the whole number of a Clamp setting, which reads as the bound it passes. A toggle
//     takes on, yes, true, 1 and the other toggle words in any case, spaces around them ignored. A number or a length whose zero means no
//     limit (Unlimited) takes none, null, unlimited, infinite, infinity, inf and ∞ in any case, and any number under 0, as that zero.
//  4. A blank text reads the default where blank is not a value. An Empty setting takes its empty value as a value.
//  5. A text or a choice that is not blank is read as written, even when it is not an option or does not start as it must, and the row
//     shows invalid. Its default would name another place or thing, and the reader that looks a name up refuses one that it does not know.
//     A choice written in another case or with spaces around it is read as the option it spells.
//  6. A path in a shape that no reader may use reads the default.
//  7. A list is judged item by item: an item that is not text, a path in an unusable shape and a reference that stands for nothing are
//     left out. A list or a table written as one text is read as JSON. A list written as one text that does not start with [ is also
//     read by its Split: words split at commas and spaces, names at commas and new lines, one item for each line, or arguments split as
//     a shell splits them. A text that starts with [ and is no JSON list is no list, and the default applies.
//  8. A bare number from a file or a variable counts in the unit that the setting keeps. A number with a unit word, such as 50% or
//     2 GiB, means the same from every source.
//  9. The row shows invalid exactly when the deciding source holds a value that was not taken whole (Invalid).
//  10. A reader that must not fall back to a default asks Unusable and refuses.

// plain returns the value that a written value spells for the setting's kind, before it is checked.
// A toggle takes a word such as on or yes, and the numbers 1 and 0. A number takes text. A list and a table take one text. A choice takes
// its option in any case. A number or a length whose zero means no limit takes a word for no limit and a number under 0 as that zero.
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
			if on, ok := toggleWords[strings.ToLower(trimmed)]; ok {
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
		// A number that a session's layer holds in another width counts as the same number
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
		// A list that a session's layer holds as a list of text counts as the same list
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

// Words a setting whose zero means no limit reads as that zero, in lower case
var limitlessWords = []string{"none", "null", "unlimited", "infinite", "infinity", "inf", "∞"}

// limitless reports whether a written value means no limit to a setting whose zero means no limit (Unlimited): one of limitlessWords in
// any case with spaces around it, or a number or a length under 0, written as one or as text of one, a unit after it or not. Always false
// for any other setting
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
			return n < 0
		}
		// A number that a session's layer holds in another width
		switch held := reflect.ValueOf(value); {
		case held.CanInt():
			return held.Int() < 0
		case held.CanFloat():
			return held.Float() < 0
		}
	case Duration:
		if isText {
			value = text
		}
		length, ok := Length(value, s.unit())
		return ok && length < 0
	}
	return false
}

// optionSpelled returns the option of the choice that the text spells: the one written exactly so first, then the one it spells in any
// case with spaces around it ignored. false when it spells none, or the choice lists no options
func (s Setting) optionSpelled(text string) (string, bool) {
	if s.Options == nil {
		return "", false
	}
	options := s.Options()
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

// Split is how a list written as one text splits into its items when the text is no JSON list.
type Split int

const (
	// SplitWords splits at commas, spaces and new lines. Its items are names, ids, addresses and other words that hold none of them.
	SplitWords Split = iota
	// SplitLines takes each line that is not blank as one item. Its items are phrases that may hold spaces and commas, such as commands,
	// patterns and sentences.
	SplitLines
	// SplitArgs splits as a shell splits a command line, quotes keeping spaces and commas in one item. Its items are the arguments of a
	// program.
	SplitArgs
	// SplitCommas splits at commas and new lines and keeps spaces. Its items are names that may hold spaces, such as the title of a chat,
	// the name of a role, or a person written with their address or a phone number written in groups.
	SplitCommas
)

// SplitNames are the words a manifest or a skill names a Split by, in the order they are said: words, names, lines and arguments
var SplitNames = []string{"words", "names", "lines", "arguments"}

// SplitNamed returns the Split for a word from SplitNames, matched in any case, and whether the word is known. An empty word gives
// SplitWords, the default. Any other word is unknown, and SplitWords is used instead.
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

// Listed returns the items that a list written as one text holds, as the rule reads them from a file or a variable, and whether the text
// spells a list: a JSON list, or the text split by the setting's Split. A text typed for the list reads the same.
func (s Setting) Listed(text string) ([]any, bool) {
	return s.Split.items(strings.TrimSpace(text))
}

// said says how a list written as one text that is no JSON list splits, as the example of a config.yaml says it.
func (s Split) said() string {
	switch s {
	case SplitLines:
		return "each line is one item"
	case SplitArgs:
		return "its items are split as a shell splits a command line"
	case SplitCommas:
		return "its items are split at commas and new lines"
	}
	return "its items are split at commas and spaces"
}

// items returns the items that one trimmed text spells, and whether it spells a list.
// A text that starts with [ is a JSON list or no list. Any other text splits by the Split.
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
			// A quote left open keeps the text as one item rather than none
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

// judge applies the rule to one written value, with its references already read.
// It returns the value that the setting accepts, whether the setting accepts a value, and whether it accepted the full written value.
// With written set, a text that holds a reference is taken as it is written, because it is read for showing and not for use.
func (s Setting) judge(value any, written bool) (out any, set, whole bool) {
	if value == nil {
		return nil, false, true
	}
	text, isText := value.(string)
	if isText && written && Referencing(text) {
		return value, true, true
	}
	// A blank where blank is not a value, and a reference that nothing reads, write nothing that the setting can take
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
		// Named values of any kind are a table, as a session's layer may hold them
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

// clamped returns a number of a Clamp setting written outside its bounds as the bound it passes, and whether it is one. A fraction where
// the setting takes whole numbers is no such number, and reads the default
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

// judgeList judges a list item by item and leaves out each item that the setting can't take.
// An item that is not an option stays, as a text does, and the list then counts as not whole.
func (s Setting) judgeList(items []any, written bool) (out any, set, whole bool) {
	// A list of records keeps its records as they are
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

// taken returns the value that the setting accepts from one written value, and whether the setting accepts a value.
func (s Setting) taken(value any, written bool) (any, bool) {
	out, set, _ := s.judge(value, written)
	return out, set
}

// Taken is the reader's verdict on one value written for the setting, its references already read, as Expanded reads them: the value the
// setting reads from it, whether the setting takes a value from it at all, and whether it took the whole of it. A list or a table written
// as one text that the reader reads, such as a JSON list in quotes, is taken whole, so a check that judges a written value as the reader
// does asks it before it calls the value invalid
func (s Setting) Taken(value any) (out any, set, whole bool) {
	return s.judge(value, false)
}

// judged applies the rule to the source that decides the setting.
// It reports whether any source writes the setting, whether that source sets it, and whether its whole value was taken.
func (c *Config) judged(setting Setting) (written, set, whole bool) {
	look := c.planner()
	read := reading{look: look, path: look.path(setting.Key)}
	if pin, pinned := c.pinnedAt(read.path); pinned {
		// A pin below a table adds its keys to the table and decides nothing for the whole
		if _, partial := pin.(map[string]any); !partial || setting.Kind() != Table {
			_, set, whole = setting.judge(read.canon(pin), false)
			return true, set, whole
		}
	}
	for _, variable := range setting.Env {
		if text := c.Getenv(variable); strings.TrimSpace(text) != "" {
			// Variables are not expanded, so a reference in one stands for nothing
			if Referencing(text) {
				return true, false, false
			}
			_, set, whole = setting.judge(text, false)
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
