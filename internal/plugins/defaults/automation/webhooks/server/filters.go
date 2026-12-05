package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A {dotted.field} of a template
var templateField = regexp.MustCompile(`\{([a-zA-Z0-9_.]+)\}`)

// eventBudget and fieldBudget are the model's context budgets, in characters, for an event's JSON and for one object or list field in a
// webhook prompt.
const (
	eventBudget = 4000
	fieldBudget = 2000
)

// dumped gives a value's JSON for the agent. JSON over the limit, the model's context budget for the value, is cut and ends with a marker
// that says how many characters are shown.
func dumped(value any, limit int) string {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Sprint(value)
	}
	text := string(data)
	if total := utf8.RuneCountInString(text); total > limit {
		return strs.Head(text, limit) + fmt.Sprintf("\n... [cut: %d of %d characters shown]", limit, total)
	}
	return text
}

// The prompt of an event: the template filled in, or the event whole when the webhook has none
func prompt(template string, payload any, event, hook string) string {
	if strings.TrimSpace(template) == "" {
		return fmt.Sprintf("The webhook %s took a %s event, which follows.\n\n```json\n%s\n```", hook, event, dumped(payload, eventBudget))
	}
	return fill(template, payload, event, "null")
}

// Template with {__raw__} as the payload's JSON, {event_type} as the event's type and every other {dotted.field} as that field of the
// payload: an object or a list as JSON, nothing as none, and a field that is not there left as written
func fill(text string, payload any, event, none string) string {
	return templateField.ReplaceAllStringFunc(text, func(match string) string {
		key := match[1 : len(match)-1]
		switch key {
		case "__raw__":
			return dumped(payload, eventBudget)
		case "event_type":
			return event
		}
		value := payload
		for _, part := range strings.Split(key, ".") {
			object, ok := value.(map[string]any)
			if !ok {
				return match
			}
			if value, ok = object[part]; !ok {
				return match
			}
		}
		switch v := value.(type) {
		case map[string]any, []any:
			return dumped(v, fieldBudget)
		case nil:
			return none
		}
		return fmt.Sprint(value)
	})
}

// Whether a template still holds a field no event filled in
func unfilled(text string) bool {
	return templateField.MatchString(text)
}

// A field that is not in the event
type missing struct{}

// Value of a dotted field: payload, event, event_type and headers name those first, otherwise the payload's own fields. Missing when it is
// not there
func resolve(field string, payload any, event string, headers map[string]any) any {
	var parts []string
	for _, part := range strings.Split(strings.TrimSpace(field), ".") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return missing{}
	}
	inner := payload
	if object, ok := payload.(map[string]any); ok {
		if nested, ok := object["payload"]; ok {
			inner = nested
		}
	}
	context := map[string]any{"payload": inner, "event": event, "event_type": event, "headers": headers}
	value := payload
	if head, ok := context[parts[0]]; ok {
		value, parts = head, parts[1:]
	}
	for _, part := range parts {
		switch v := value.(type) {
		case map[string]any:
			found, ok := v[part]
			if !ok {
				return missing{}
			}
			value = found
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(v) || !digits(part) {
				return missing{}
			}
			value = v[index]
		default:
			return missing{}
		}
	}
	return value
}

func digits(text string) bool {
	return text != "" && strings.IndexFunc(text, func(r rune) bool { return !unicode.IsDigit(r) }) < 0
}

// A value with its numbers as float64, so 1 and 1.0 are the same
func plain(value any) any {
	switch v := value.(type) {
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return f
		}
		return v.String()
	case int:
		return float64(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = plain(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = plain(item)
		}
		return out
	}
	return value
}

func equal(a, b any) bool {
	return reflect.DeepEqual(plain(a), plain(b))
}

// Text a filter compares, JSON for an object or a list, empty for a field that is not there
func text(value any) string {
	switch v := value.(type) {
	case missing:
		return ""
	case map[string]any, []any:
		data, _ := json.Marshal(v)
		return string(data)
	case nil:
		return "null"
	}
	return fmt.Sprint(value)
}

// Whether the item is in the container: one of a list, a key of an object, a part of text
func within(item, container any) bool {
	switch c := container.(type) {
	case []any:
		return slices.ContainsFunc(c, func(element any) bool { return equal(element, item) })
	case map[string]any:
		key, ok := item.(string)
		if !ok {
			return false
		}
		_, found := c[key]
		return found
	case string:
		needle, ok := item.(string)
		return ok && strings.Contains(c, needle)
	}
	return false
}

// Values of a file a filter names, its variables those of the profile's environment and from the profile's folder when relative: a JSON
// list, the keys of a JSON object, otherwise each line
func fileValues(cfg *config.Config, name any) []any {
	path, ok := name.(string)
	if !ok || strings.TrimSpace(path) == "" {
		return nil
	}
	environ := cfg.Environ()
	path = fsx.ExpandHome(os.Expand(strings.TrimSpace(path), func(variable string) string { return environ[variable] }))
	if !filepath.IsAbs(path) {
		path = filepath.Join(cfg.ProfileDir(cfg.Profile()), path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		log.Warn().Str("path", path).Err(err).Msg("A webhook filter could not read its file")
		return nil
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var decoded any
	if decoder.Decode(&decoded) == nil {
		switch v := decoded.(type) {
		case []any:
			return v
		case map[string]any:
			out := make([]any, 0, len(v))
			for key := range v {
				out = append(out, key)
			}
			return out
		}
		return []any{decoded}
	}
	var out []any
	for line := range strings.SplitSeq(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// Whether the event passes one filter: all, any and not first, then the operator of a field
func matches(cfg *config.Config, spec any, payload any, event string, headers map[string]any) bool {
	object, ok := spec.(map[string]any)
	if !ok {
		log.Warn().Any("filter", spec).Msg("A webhook filter that is not an object was skipped")
		return false
	}
	for _, key := range []string{"all", "any"} {
		items, found := object[key]
		if !found {
			continue
		}
		list, ok := items.([]any)
		if !ok {
			return false
		}
		for _, item := range list {
			passed := matches(cfg, item, payload, event, headers)
			if key == "all" && !passed {
				return false
			}
			if key == "any" && passed {
				return true
			}
		}
		return key == "all"
	}
	if inner, found := object["not"]; found {
		return !matches(cfg, inner, payload, event, headers)
	}
	field, _ := object["field"].(string)
	value := resolve(field, payload, event, headers)
	_, absent := value.(missing)
	if _, hasExists := object["exists"]; !hasExists && object["missing"] == true {
		return absent
	}
	for _, op := range []string{"exists", "equals", "not_equals", "contains", "in", "in_file", "regex"} {
		arg, found := object[op]
		if !found {
			continue
		}
		switch op {
		case "exists":
			want, _ := arg.(bool)
			return !absent == want
		case "equals":
			return !absent && equal(value, arg)
		case "not_equals":
			return absent || !equal(value, arg)
		case "contains":
			switch value.(type) {
			case missing:
				return false
			case []any, map[string]any:
				return within(arg, value)
			}
			return arg != nil && strings.Contains(text(value), fmt.Sprint(arg))
		case "in":
			list, ok := arg.([]any)
			return ok && !absent && within(value, list)
		case "in_file":
			return !absent && within(value, fileValues(cfg, arg))
		case "regex":
			pattern, ok := arg.(string)
			if absent || !ok {
				return false
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				log.Warn().Str("pattern", pattern).Err(err).Msg("A webhook filter's pattern is not valid")
				return false
			}
			return re.MatchString(text(value))
		}
	}
	log.Warn().Any("filter", spec).Msg("A webhook filter has no operator, so it never passes")
	return false
}

// Whether the event passes the webhook's filters: every one of a list, or the one filter of an object
func passes(cfg *config.Config, filters json.RawMessage, payload any, event string, headers map[string]any) bool {
	if len(bytes.TrimSpace(filters)) == 0 {
		return true
	}
	decoder := json.NewDecoder(bytes.NewReader(filters))
	decoder.UseNumber()
	var spec any
	if err := decoder.Decode(&spec); err != nil {
		return false
	}
	switch v := spec.(type) {
	case nil:
		return true
	case map[string]any:
		return matches(cfg, v, payload, event, headers)
	case []any:
		for _, one := range v {
			if !matches(cfg, one, payload, event, headers) {
				return false
			}
		}
		return true
	}
	return false
}

// What is wrong with filters as typed, nil when they read as a filter or a list of them
func checkFilters(filters string) error {
	if strings.TrimSpace(filters) == "" {
		return nil
	}
	var spec any
	if err := json.Unmarshal([]byte(filters), &spec); err != nil {
		return fmt.Errorf("The filters are not JSON: %v. Write one as {\"field\": \"action\", \"equals\": \"opened\"}.", err)
	}
	switch spec.(type) {
	case map[string]any, []any:
		return nil
	}
	return errors.New("The filters must be a filter, such as {\"field\": \"action\", \"equals\": \"opened\"}, or a list of them.")
}
