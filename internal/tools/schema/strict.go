package schema

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// How Strict keeps a schema beyond the core it always keeps
type Strictness struct {
	// A union is flattened to its strongest branch, for a model that refuses unions, as Claude does through Antigravity
	Flatten bool
	// An object nothing in it requires is given a property it requires: reason at the root of a tool that takes nothing, _ deeper, as the
	// validated function calling of Antigravity insists on
	Placeholders bool
}

// Descriptions of the properties Strict adds as placeholders, by which Unplaced knows them in a call's arguments
const (
	ReasonPlaceholder = "Brief explanation of why you are calling this tool"
	EmptyPlaceholder  = "Placeholder of an object that takes nothing. Always pass true."
)

// Keys of a schema Strict keeps
var strictKeys = []string{"type", "description", "nullable", "enum", "properties", "required", "items", "anyOf"}

// Constraints Strict moves into the description, in the order they are written there
var strictHints = []string{"format", "pattern", "minLength", "maxLength", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum",
	"multipleOf", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties", "default", "examples", "example"}

// Order of the types a flattened union keeps, the first present winning
var strongest = []string{"object", "array", "string", "number", "integer", "boolean"}

// Strict returns a tool's parameters as Antigravity's backend takes them: its local refs put in place, allOf merged, const as a one-member
// enum, a type union as one type and nullable, constraints and enums of anything but text written into the description, required naming
// only properties it has, an object with properties typed as one and an array given items. A union is kept as anyOf branches, or flattened
// as asked, and objects get the placeholders asked for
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

// One schema kept strict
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

// The node with the branches of its allOf merged into it: their properties added, their required joined, any other key kept where the node
// has none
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

// Branches of the node's anyOf and oneOf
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

// The strongest of union branches already kept strict: an object, then an array, then text, then numbers, then a switch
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

// Required names of a node that its properties have, each once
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

// A value written into a description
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

// JSON text of a value
func marshal(value any) (string, error) {
	data, err := json.Marshal(value)
	return string(data), err
}

// place gives every object nothing in it requires a placeholder it requires: reason at the root of a tool that takes nothing, _ elsewhere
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

// Unplaced takes out of a call's arguments the placeholders Strict gave the schema it was declared with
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
