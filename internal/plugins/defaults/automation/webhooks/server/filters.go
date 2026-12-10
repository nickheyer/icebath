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

// templateField matches {dotted.field} placeholders in templates.
var templateField = regexp.MustCompile(`\{([a-zA-Z0-9_.]+)\}`)

// eventBudget and fieldBudget are the character limits for serialized event JSON and nested fields in webhook prompts.
const (
	eventBudget = 4000
	fieldBudget = 2000
)

// dumped formats value as indented JSON, truncating beyond limit with a character-count marker.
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

// prompt renders the webhook prompt template, or formats the full payload if no template is set.
func prompt(template string, payload any, event, hook string) string {
	if strings.TrimSpace(template) == "" {
		return fmt.Sprintf("Webhook %s received a %s event:\n\n```json\n%s\n```", hook, event, dumped(payload, eventBudget))
	}
	return fill(template, payload, event, "null")
}

// fill substitutes {__raw__}, {event_type}, and {dotted.field} placeholders from payload, leaving unknown fields intact.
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

// unfilled reports whether text still contains unresolved template placeholders.
func unfilled(text string) bool {
	return templateField.MatchString(text)
}

// missing marks a field absent from the event.
type missing struct{}

// resolve looks up a dotted field in payload, event, event_type, or headers, returning missing if not found.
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

// plain normalizes numeric types to float64 so 1 and 1.0 compare equal.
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

// text converts a resolved value to a string for filter comparison.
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

// within reports whether item is present in a slice, map keys, or substring.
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

// fileValues loads comparison values from a JSON array, JSON object keys, or non-empty lines in a file.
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
		log.Warn().Str("path", path).Err(err).Msg("Webhook filter failed to read file")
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

// matches evaluates a single filter rule against the event.
func matches(cfg *config.Config, spec any, payload any, event string, headers map[string]any) bool {
	object, ok := spec.(map[string]any)
	if !ok {
		log.Warn().Any("filter", spec).Msg("Skipped non-object webhook filter")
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
				log.Warn().Str("pattern", pattern).Err(err).Msg("Invalid regex pattern in webhook filter")
				return false
			}
			return re.MatchString(text(value))
		}
	}
	log.Warn().Any("filter", spec).Msg("Webhook filter has no operator and never matches")
	return false
}

// passes evaluates a webhook's filter object or array of filter objects.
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

// checkFilters validates that filters is empty, a filter object, or an array of filter objects.
func checkFilters(filters string) error {
	if strings.TrimSpace(filters) == "" {
		return nil
	}
	var spec any
	if err := json.Unmarshal([]byte(filters), &spec); err != nil {
		return fmt.Errorf("Filters must be valid JSON: %v. Example: {\"field\": \"action\", \"equals\": \"opened\"}.", err)
	}
	switch spec.(type) {
	case map[string]any, []any:
		return nil
	}
	return errors.New("Filters must be a filter object (for example, {\"field\": \"action\", \"equals\": \"opened\"}) or an array of filter objects.")
}
