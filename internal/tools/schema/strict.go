package schema

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Strictness configures optional transformations applied by Strict.
type Strictness struct {
	// Flatten collapses unions to their highest-priority branch for models that reject unions.
	Flatten bool
	// Placeholders injects required placeholder fields into objects with no required properties.
	Placeholders bool
}

// Placeholder descriptions used by Unplaced to identify and strip injected fields.
const (
	ReasonPlaceholder = "Brief explanation of why you are calling this tool"
	EmptyPlaceholder  = "Placeholder for an empty object. Always pass true."
)

// Schema keys preserved by Strict.
var strictKeys = []string{"type", "description", "nullable", "enum", "properties", "required", "items", "anyOf"}

// Constraint keywords folded into descriptions by Strict, in output order.
var strictHints = []string{"format", "pattern", "minLength", "maxLength", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum",
	"multipleOf", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties", "default", "examples", "example"}

// Type precedence used when flattening unions.
var strongest = []string{"object", "array", "string", "number", "integer", "boolean"}

// Strict converts tool parameters into a restricted schema subset for Antigravity:
// it inlines local refs, merges allOf, turns const into enum, moves numeric/non-string enums
// and constraints into descriptions, filters required fields, and optionally flattens unions
// or adds required placeholders.
func Strict(parameters map[string]any, how Strictness) map[string]any {
	root := Inlined(parameters)
	cleaned := strict(root, how)
	if cleaned["type"] == nil {
		cleaned["type"] = "object"
	}
	if cleaned["type"] == "object" && cleaned["properties"] == nil {
		cleaned["properties"] = map[string]any{}
	}
	if how.Placeholders {
		place(cleaned, true)
	}
	return cleaned
}

// strict normalizes a single schema node into the restricted subset.
func strict(node map[string]any, how Strictness) map[string]any {
	node = merged(node)
	var hints []string
	out := map[string]any{}
	description, _ := node["description"].(string)
	if constant, ok := node["const"]; ok {
		if _, listed := node["enum"]; !listed {
			node["enum"] = []any{constant}
		}
	}
	nullable, _ := node["nullable"].(bool)
	kind := ""
	switch t := node["type"].(type) {
	case string:
		kind = t
	case []any:
		for _, member := range t {
			if s, ok := member.(string); ok {
				if s == "null" {
					nullable = true
				} else if kind == "" {
					kind = s
				}
			}
		}
	}
	branches := unionOf(node)
	if len(branches) > 0 {
		var kept []any
		for _, branch := range branches {
			if t, _ := branch["type"].(string); t == "null" {
				nullable = true
				continue
			}
			kept = append(kept, strict(branch, how))
		}
		switch {
		case len(kept) == 0:
		case how.Flatten || len(kept) == 1:
			best := pick(kept)
			for key, value := range best {
				if key == "description" {
					if text, _ := value.(string); text != "" && !strings.Contains(description, text) {
						description = strings.TrimSpace(description + " " + text)
					}
					continue
				}
				if _, set := out[key]; !set {
					out[key] = value
				}
			}
			if t, _ := best["type"].(string); kind == "" {
				kind = t
			}
		default:
			out["anyOf"] = kept
		}
	}
	if kind != "" {
		out["type"] = kind
	}
	for _, key := range strictHints {
		if value, ok := node[key]; ok && value != nil {
			hints = append(hints, fmt.Sprintf("%s: %s", key, written(value)))
		}
	}
	if enum, ok := node["enum"].([]any); ok && len(enum) > 0 {
		texts, plain := []any{}, true
		for _, member := range enum {
			if s, ok := member.(string); ok {
				texts = append(texts, s)
			} else {
				plain = false
			}
		}
		if plain && (kind == "" || kind == "string") {
			out["enum"], out["type"] = texts, "string"
		} else {
			var words []string
			for _, member := range enum {
				words = append(words, written(member))
			}
			hints = append(hints, "one of: "+strings.Join(words, ", "))
		}
	}
	if props, ok := node["properties"].(map[string]any); ok {
		cleaned := map[string]any{}
		for name, raw := range props {
			if sub, ok := raw.(map[string]any); ok {
				cleaned[name] = strict(sub, how)
			} else {
				cleaned[name] = map[string]any{"type": "string"}
			}
		}
		out["properties"], out["type"] = cleaned, "object"
		if required := requiredOf(node["required"], cleaned); len(required) > 0 {
			out["required"] = required
		}
	}
	if out["type"] == "array" || node["items"] != nil {
		items, _ := node["items"].(map[string]any)
		if items == nil {
			out["items"] = map[string]any{"type": "string"}
		} else {
			out["items"] = strict(items, how)
		}
		if out["type"] == nil {
			out["type"] = "array"
		}
	}
	if len(hints) > 0 {
		description = strings.TrimSpace(description + " (" + strings.Join(hints, "; ") + ")")
	}
	if description != "" {
		out["description"] = description
	}
	if nullable {
		out["nullable"] = true
	}
	for key := range out {
		if !slices.Contains(strictKeys, key) {
			delete(out, key)
		}
	}
	return out
}

// merged folds allOf branches into node, combining properties and required fields.
func merged(node map[string]any) map[string]any {
	all, ok := node["allOf"].([]any)
	if !ok || len(all) == 0 {
		return node
	}
	out := maps.Clone(node)
	delete(out, "allOf")
	props, _ := out["properties"].(map[string]any)
	props = maps.Clone(props)
	required, _ := out["required"].([]any)
	required = slices.Clone(required)
	for _, raw := range all {
		branch, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		branch = merged(branch)
		for key, value := range branch {
			switch key {
			case "properties":
				extra, _ := value.(map[string]any)
				if props == nil && len(extra) > 0 {
					props = map[string]any{}
				}
				for name, sub := range extra {
					props[name] = sub
				}
			case "required":
				more, _ := value.([]any)
				required = append(required, more...)
			default:
				if _, set := out[key]; !set {
					out[key] = value
				}
			}
		}
	}
	if props != nil {
		out["properties"] = props
	}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

// unionOf collects object branches from anyOf and oneOf.
func unionOf(node map[string]any) []map[string]any {
	var out []map[string]any
	for _, key := range []string{"anyOf", "oneOf"} {
		list, _ := node[key].([]any)
		for _, raw := range list {
			if branch, ok := raw.(map[string]any); ok {
				out = append(out, branch)
			}
		}
	}
	return out
}

// pick selects the highest-priority branch from a flattened union.
func pick(branches []any) map[string]any {
	for _, kind := range strongest {
		for _, raw := range branches {
			if branch, _ := raw.(map[string]any); branch["type"] == kind {
				return branch
			}
		}
	}
	first, _ := branches[0].(map[string]any)
	return first
}

// requiredOf returns deduplicated required field names that exist in props.
func requiredOf(raw any, props map[string]any) []any {
	list, _ := raw.([]any)
	var out []any
	for _, name := range list {
		if s, ok := name.(string); ok && props[s] != nil && !slices.Contains(out, any(s)) {
			out = append(out, s)
		}
	}
	return out
}

// written formats a value for inclusion in a description hint.
func written(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	data, err := marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return data
}

// marshal encodes value as JSON text.
func marshal(value any) (string, error) {
	data, err := json.Marshal(value)
	return string(data), err
}

// place injects required placeholder fields into objects that have no required properties.
func place(node map[string]any, root bool) {
	if node["type"] == "object" {
		props, _ := node["properties"].(map[string]any)
		if props == nil {
			props = map[string]any{}
			node["properties"] = props
		}
		for _, raw := range props {
			if sub, ok := raw.(map[string]any); ok {
				place(sub, false)
			}
		}
		required, _ := node["required"].([]any)
		switch {
		case root && len(props) == 0:
			props["reason"] = map[string]any{"type": "string", "description": ReasonPlaceholder}
			node["required"] = []any{"reason"}
		case len(required) == 0:
			props["_"] = map[string]any{"type": "boolean", "description": EmptyPlaceholder}
			node["required"] = []any{"_"}
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		place(items, false)
	}
	if list, ok := node["anyOf"].([]any); ok {
		for _, raw := range list {
			if branch, ok := raw.(map[string]any); ok {
				place(branch, false)
			}
		}
	}
}

// Unplaced returns a copy of args with placeholder fields added by Strict removed.
func Unplaced(declared map[string]any, args map[string]any) map[string]any {
	if args == nil {
		return args
	}
	out := maps.Clone(args)
	unplace(declared, out)
	return out
}

func unplace(schema map[string]any, args map[string]any) {
	props, _ := schema["properties"].(map[string]any)
	for name, raw := range props {
		sub, _ := raw.(map[string]any)
		if description, _ := sub["description"].(string); description == ReasonPlaceholder || description == EmptyPlaceholder {
			delete(args, name)
			continue
		}
		switch value := args[name].(type) {
		case map[string]any:
			inner := maps.Clone(value)
			unplace(sub, inner)
			args[name] = inner
		case []any:
			items, _ := sub["items"].(map[string]any)
			list := slices.Clone(value)
			for i, item := range list {
				if object, ok := item.(map[string]any); ok {
					inner := maps.Clone(object)
					unplace(items, inner)
					list[i] = inner
				}
			}
			args[name] = list
		}
	}
}
