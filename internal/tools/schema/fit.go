// Package schema prepares JSON schemas before a model receives them, and is the tools host's only place for this work: it repairs values
// that providers reject, sanitizes every tool's parameters during the single assembly run, builds the subsets that a single provider
// accepts, and records the keys that a sanitized schema renamed, so a tool call can be read back with the original keys.
package schema

import (
	"encoding/json"
	"maps"
	"slices"
)

// Deepest a schema is fitted to, past which it is sent as it is, so a schema that holds itself never runs the walk out of stack
const schemaDepth = 128

// Keywords of a JSON schema by the value each must hold
var (
	// Names each mapped to a schema, besides properties
	namedSchemas = []string{"patternProperties", "$defs", "definitions", "dependentSchemas"}
	// One schema, whose absence constrains nothing
	soleSchemas = []string{"additionalProperties", "unevaluatedProperties", "propertyNames", "additionalItems", "unevaluatedItems", "contains",
		"not", "if", "then", "else", "contentSchema"}
	// Schemas a value matches any, exactly one or all of
	unionSchemas = []string{"anyOf", "oneOf", "allOf"}
	// A word, a number or a flag
	scalarKeywords = []string{"title", "description", "format", "pattern", "$ref", "$id", "$schema", "$anchor", "$dynamicRef", "$dynamicAnchor",
		"$comment", "contentEncoding", "contentMediaType", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
		"minLength", "maxLength", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties", "minContains", "maxContains",
		"readOnly", "writeOnly", "deprecated", "nullable"}
	// Types a schema names
	schemaTypes = []string{"object", "array", "string", "number", "integer", "boolean", "null"}
)

// Tools in the OpenAI shape with the parameters of each function in a form every provider takes, as Fit makes them, and a description of
// null left out: the list itself when every tool already was, otherwise a copy holding each tool that was as the very map it is. And
// whether any needed it
func FitTools(tools []map[string]any) ([]map[string]any, bool) {
	var out []map[string]any
	for i, tool := range tools {
		fitted, changed := fitTool(tool)
		if !changed {
			continue
		}
		if out == nil {
			out = slices.Clone(tools)
		}
		out[i] = fitted
	}
	if out == nil {
		return tools, false
	}
	return out, true
}

// Name of the function of a tool in the OpenAI shape, empty when it has none
func toolName(tool map[string]any) string {
	function, _ := tool["function"].(map[string]any)
	name, _ := function["name"].(string)
	return name
}

// Tool with its function fitted, and whether it needed to be
func fitTool(tool map[string]any) (map[string]any, bool) {
	function, ok := tool["function"].(map[string]any)
	if !ok || function == nil {
		return tool, false
	}
	var fitted map[string]any
	if description, has := function["description"]; has && isNull(description) {
		fitted = maps.Clone(function)
		delete(fitted, "description")
	}
	if parameters, has := function["parameters"]; has {
		if schema, changed := fitParameters(parameters); changed {
			if fitted == nil {
				fitted = maps.Clone(function)
			}
			fitted["parameters"] = schema
		}
	}
	if fitted == nil {
		return tool, false
	}
	copied := maps.Clone(tool)
	copied["function"] = fitted
	return copied, true
}

// Parameters of a function fitted, and whether they needed to be: parameters of null or of no object are those of a function that takes
// no arguments
func fitParameters(parameters any) (any, bool) {
	object, native := parameters.(map[string]any)
	if !native {
		object, _ = plain(parameters).(map[string]any)
	}
	if object == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}, true
	}
	fitted, changed := fitNode(object, 0)
	if !changed {
		return parameters, false
	}
	return fitted, true
}

// JSON schema in a form every provider takes: the schema itself when it already was, otherwise a copy, the schema given left as it was, so
// one shared between requests is never written to. No keyword whose value must be a list or an object holds null or a value of another kind
// at any depth. A required of null requires nothing, an enum of null or of nothing constrains nothing and goes, an entry of a union that is
// no schema goes, and a union of none goes. A schema of null where one must be is the empty schema, which takes anything, for a property, a
// definition, a place in a list or the items of a list, and goes elsewhere. Properties of null are none. A word, number or flag of null
// goes. What a schema holds as data, such as a default, a const or the values of an enum, and keywords it does not know are left as they
// are
func Fit(schema map[string]any) map[string]any {
	fitted, _ := fitNode(schema, 0)
	return fitted
}

// The schema as Fit makes it, and whether it needed to be
func Fitting(schema map[string]any) (map[string]any, bool) {
	return fitNode(schema, 0)
}

// One schema fitted, and whether it needed to be
func fitNode(node map[string]any, depth int) (map[string]any, bool) {
	if depth > schemaDepth {
		return node, false
	}
	var out map[string]any
	set := func(key string, value any) {
		if out == nil {
			out = maps.Clone(node)
		}
		out[key] = value
	}
	drop := func(key string) {
		if out == nil {
			out = maps.Clone(node)
		}
		delete(out, key)
	}
	// A value in place of the keyword's, or nil for the keyword to go
	put := func(key string, value any) {
		if value == nil {
			drop(key)
			return
		}
		set(key, value)
	}
	// Names the properties said with a flag of their own were required, as JSON schema's third draft did
	var lifted []any
	for key, value := range node {
		switch {
		case key == "required":
		case key == "properties":
			named, ok, changed, required := fitNames(value, depth)
			lifted = required
			switch {
			case !ok:
				set(key, map[string]any{})
			case changed:
				set(key, named)
			}
		case slices.Contains(namedSchemas, key):
			if named, ok, changed, _ := fitNames(value, depth); !ok {
				drop(key)
			} else if changed {
				set(key, named)
			}
		case key == "items":
			if fitted, changed := fitItems(value, depth); changed {
				set(key, fitted)
			}
		case key == "prefixItems":
			if fitted, changed := fitPlaces(value, depth); changed {
				put(key, fitted)
			}
		case slices.Contains(soleSchemas, key):
			if schema, ok, changed := subschema(value, depth+1); !ok {
				drop(key)
			} else if changed {
				set(key, schema)
			}
		case slices.Contains(unionSchemas, key):
			if fitted, changed := fitUnion(value, depth); changed {
				put(key, fitted)
			}
		case key == "enum":
			switch list, ok := listOf(value); {
			case ok && len(list) > 0:
			case ok || isNull(value):
				drop(key)
			default:
				set(key, []any{value})
			}
		case key == "type":
			if fitted, changed := fitType(value); changed {
				put(key, fitted)
			}
		case key == "examples":
			if _, ok := listOf(value); !ok {
				if isNull(value) {
					drop(key)
				} else {
					set(key, []any{value})
				}
			}
		case key == "dependentRequired" || key == "dependencies":
			if fitted, changed := fitDependencies(value, key == "dependencies", depth); changed {
				put(key, fitted)
			}
		case slices.Contains(scalarKeywords, key):
			if isNull(value) {
				drop(key)
			}
		}
	}
	if value, has := node["required"]; has || len(lifted) > 0 {
		if names, changed := fitRequired(value, has, lifted); changed {
			put("required", names)
		}
	}
	if out == nil {
		return node, false
	}
	return out, true
}

// Names each mapped to a schema, fitted: whether the value is such an object, whether it needed repair, and the names whose schemas said
// with a flag of their own that they are required, as JSON schema's third draft did. A name whose schema is null or no schema keeps the
// empty schema
func fitNames(value any, depth int) (any, bool, bool, []any) {
	names, native := value.(map[string]any)
	if !native {
		names, _ = plain(value).(map[string]any)
	}
	if names == nil {
		return nil, false, true, nil
	}
	var out map[string]any
	var required []any
	for _, name := range slices.Sorted(maps.Keys(names)) {
		child := names[name]
		if flag, said := draftRequired(child); said && flag {
			required = append(required, name)
		}
		schema, ok, changed := subschema(child, depth+1)
		if !changed {
			continue
		}
		if !ok {
			schema = map[string]any{}
		}
		if out == nil {
			out = maps.Clone(names)
		}
		out[name] = schema
	}
	switch {
	case out != nil:
		return out, true, true, required
	case native:
		return names, true, false, required
	}
	return value, true, false, required
}

// Whether a property's schema says with a flag of its own that the property is required, as JSON schema's third draft did, and whether
// it says so either way
func draftRequired(schema any) (required, said bool) {
	object, ok := schema.(map[string]any)
	if !ok {
		object, _ = plain(schema).(map[string]any)
	}
	required, said = object["required"].(bool)
	return required, said
}

// Schema a value stands for where one must be, whether it stands for one, and whether it needed repair: an object fitted, a flag as it
// is, and the name of a type as the schema of that type. null and any other value stand for none
func subschema(value any, depth int) (any, bool, bool) {
	switch v := value.(type) {
	case bool:
		return v, true, false
	case map[string]any:
		if v == nil {
			return nil, false, true
		}
		fitted, changed := fitNode(v, depth)
		return fitted, true, changed
	}
	switch v := plain(value).(type) {
	case bool:
		return value, true, false
	case string:
		if slices.Contains(schemaTypes, v) {
			return map[string]any{"type": v}, true, true
		}
	case map[string]any:
		if fitted, changed := fitNode(v, depth); changed {
			return fitted, true, true
		}
		return value, true, false
	}
	return nil, false, true
}

// Items of a list fitted, one schema for every item or one for each place, and whether they needed to be: null, a list of no places or
// no schema is the empty schema, which takes any item, as an array schema without items is one some providers refuse
func fitItems(value any, depth int) (any, bool) {
	if list, ok := listOf(value); ok {
		if len(list) == 0 {
			return map[string]any{}, true
		}
		return fitPlaces(value, depth)
	}
	schema, ok, changed := subschema(value, depth+1)
	if !ok {
		return map[string]any{}, true
	}
	return schema, changed
}

// Schemas by their place in a list fitted, and whether they needed to be: a place whose schema is null or no schema keeps the empty
// schema, so each place after it keeps its own, a lone schema is a list of it, and a list of none goes. nil when it goes
func fitPlaces(value any, depth int) (any, bool) {
	list, ok := listOf(value)
	if !ok {
		if schema, isSchema, _ := subschema(value, depth+1); isSchema {
			return []any{schema}, true
		}
		return nil, true
	}
	if len(list) == 0 {
		return nil, true
	}
	fitted, changed := make([]any, len(list)), false
	for i, item := range list {
		schema, isSchema, repaired := subschema(item, depth+1)
		if !isSchema {
			schema = map[string]any{}
		}
		fitted[i], changed = schema, changed || repaired
	}
	if !changed {
		return value, false
	}
	return fitted, true
}

// Schemas of a union fitted, and whether they needed to be: an entry that is no schema goes, a lone schema is a list of it, and a union
// of none goes. nil when it goes
func fitUnion(value any, depth int) (any, bool) {
	list, ok := listOf(value)
	if !ok {
		if schema, isSchema, _ := subschema(value, depth+1); isSchema {
			return []any{schema}, true
		}
		return nil, true
	}
	fitted, changed := make([]any, 0, len(list)), false
	for _, item := range list {
		schema, isSchema, repaired := subschema(item, depth+1)
		changed = changed || repaired
		if isSchema {
			fitted = append(fitted, schema)
		}
	}
	switch {
	case len(fitted) == 0:
		return nil, true
	case !changed:
		return value, false
	}
	return fitted, true
}

// Type a schema names fitted, and whether it needed to be: a word as it is, a list as the words in it once each, and null, a list of
// none or anything else that names no type goes. nil when it goes
func fitType(value any) (any, bool) {
	switch value.(type) {
	case string:
		return value, false
	case []any, []string:
	default:
		if _, ok := plain(value).(string); ok {
			return value, false
		}
	}
	list, ok := listOf(value)
	if !ok {
		return nil, true
	}
	names := distinct(list)
	switch {
	case len(names) == 0:
		return nil, true
	case len(names) == len(list):
		return value, false
	}
	return names, true
}

// Names a schema requires fitted, and whether they needed to be: null or a value that names none requires nothing, a lone name is a list
// of it, entries that are no text and repeats go, and the names its properties said with a flag were required join them. nil for a flag
// with none to join, which names the schema itself required, as its parent now holds
func fitRequired(value any, has bool, lifted []any) (any, bool) {
	list, isList := listOf(value)
	if has && isList && len(lifted) == 0 {
		names := distinct(list)
		if len(names) == len(list) {
			return value, false
		}
		return names, true
	}
	if _, flag := value.(bool); flag && len(lifted) == 0 {
		return nil, true
	}
	if word, ok := value.(string); ok {
		list = []any{word}
	}
	return distinct(slices.Concat(list, lifted)), true
}

// Names mapped to what each depends on fitted, and whether they needed to be: the names its property requires, or, where schemas may stand
// too as the dependencies of the older drafts allow, a schema. A lone name is a list of it, and an entry of null or of neither goes; nil
// when the value is no such object, so it goes
func fitDependencies(value any, schemas bool, depth int) (any, bool) {
	entries, native := value.(map[string]any)
	if !native {
		entries, _ = plain(value).(map[string]any)
	}
	if entries == nil {
		return nil, true
	}
	fitted, changed := make(map[string]any, len(entries)), false
	for name, entry := range entries {
		if list, ok := listOf(entry); ok {
			if names := distinct(list); len(names) == len(list) {
				fitted[name] = entry
			} else {
				fitted[name], changed = names, true
			}
			continue
		}
		if word, ok := entry.(string); ok {
			fitted[name], changed = []any{word}, true
			continue
		}
		if schemas {
			if schema, ok, repaired := subschema(entry, depth+1); ok {
				fitted[name], changed = schema, changed || repaired
				continue
			}
		}
		changed = true
	}
	if !changed {
		return value, false
	}
	return fitted, true
}

// Entries of a list that are text, each once
func distinct(list []any) []any {
	out := []any{}
	for _, item := range list {
		if _, ok := item.(string); ok && !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

// Entries of a value that encodes as a JSON list, and whether it does
func listOf(value any) ([]any, bool) {
	switch v := value.(type) {
	case nil, string, bool, float64, map[string]any:
		return nil, false
	case []any:
		return v, v != nil
	case []string:
		if v == nil {
			return nil, false
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out, true
	}
	list, ok := plain(value).([]any)
	return list, ok
}

// Whether a value encodes as null: nil, a nil map or list, or any other value whose JSON is null
func isNull(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string, bool, float64, float32, int, int64, int32, uint, uint64, uint32, json.Number:
		return false
	case map[string]any:
		return v == nil
	case []any:
		return v == nil
	case []string:
		return v == nil
	}
	return plain(value) == nil
}

// Value as JSON reads it back, for a value of a Go type the fitting does not read as it is, such as a struct, a typed map or a list of
// numbers. The value itself when it does not encode
func plain(value any) any {
	raw, err := json.Marshal(value)
	if err != nil {
		return value
	}
	var out any
	if json.Unmarshal(raw, &out) != nil {
		return value
	}
	return out
}
