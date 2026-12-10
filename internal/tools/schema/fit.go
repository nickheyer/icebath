// Package schema prepares JSON schemas before sending them to a model. It repairs
// invalid values rejected by providers, sanitizes tool parameters in one assembly pass,
// builds provider-specific subsets, and tracks renamed property keys for tool call decoding.
package schema

import (
	"encoding/json"
	"maps"
	"slices"
)

// Maximum recursion depth when fitting a schema; deeper nodes are returned unchanged.
const schemaDepth = 128

// JSON schema keywords grouped by expected value type.
var (
	// Keywords mapping names to subschemas (other than properties).
	namedSchemas = []string{"patternProperties", "$defs", "definitions", "dependentSchemas"}
	// Single-subschema keywords.
	soleSchemas = []string{"additionalProperties", "unevaluatedProperties", "propertyNames", "additionalItems", "unevaluatedItems", "contains",
		"not", "if", "then", "else", "contentSchema"}
	// Schema union keywords.
	unionSchemas = []string{"anyOf", "oneOf", "allOf"}
	// Scalar keywords.
	scalarKeywords = []string{"title", "description", "format", "pattern", "$ref", "$id", "$schema", "$anchor", "$dynamicRef", "$dynamicAnchor",
		"$comment", "contentEncoding", "contentMediaType", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
		"minLength", "maxLength", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties", "minContains", "maxContains",
		"readOnly", "writeOnly", "deprecated", "nullable"}
	// Valid JSON schema type names.
	schemaTypes = []string{"object", "array", "string", "number", "integer", "boolean", "null"}
)

// FitTools normalizes OpenAI-format tool definitions, fitting each function's parameters
// and dropping null descriptions. It returns the input slice unchanged if no tool needed repair.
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

// toolName returns the function name for an OpenAI-format tool, or "".
func toolName(tool map[string]any) string {
	function, _ := tool["function"].(map[string]any)
	name, _ := function["name"].(string)
	return name
}

// fitTool normalizes a single tool definition and reports whether it changed.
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

// fitParameters normalizes function parameters, converting null or non-object values into an empty object schema.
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

// Fit returns a copy of schema normalized for provider compatibility, or the original map if
// already valid. Null or mismatched keyword values are repaired or removed, while data
// keywords (default, const, enum values) and unknown keywords are preserved.
func Fit(schema map[string]any) map[string]any {
	fitted, _ := fitNode(schema, 0)
	return fitted
}

// Fitting returns the normalized schema from Fit and reports whether any change occurred.
func Fitting(schema map[string]any) (map[string]any, bool) {
	return fitNode(schema, 0)
}

// fitNode normalizes a single schema object and reports whether it changed.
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
	// Set key to value, or remove key when value is nil.
	put := func(key string, value any) {
		if value == nil {
			drop(key)
			return
		}
		set(key, value)
	}
	// Property names marked required via a draft-03 boolean flag.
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

// fitNames normalizes a name-to-schema map and collects draft-03 required property names.
// Invalid or null property schemas are replaced with an empty schema {}.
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

// draftRequired checks whether a property schema has a draft-03 boolean required flag.
func draftRequired(schema any) (required, said bool) {
	object, ok := schema.(map[string]any)
	if !ok {
		object, _ = plain(schema).(map[string]any)
	}
	required, said = object["required"].(bool)
	return required, said
}

// subschema normalizes a subschema value (boolean, schema object, or type name string).
// Null and unrecognized values are rejected.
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

// fitItems normalizes array items (single schema or tuple list), falling back to {} when invalid
// so providers do not reject typeless array schemas.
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

// fitPlaces normalizes a positional schema list, replacing invalid entries with {} and
// wrapping a single schema in a slice; returns nil if empty or invalid.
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

// fitUnion normalizes a union schema list, dropping invalid entries and wrapping a single
// schema in a slice; returns nil if empty.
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

// fitType normalizes a type string or deduplicated list of type strings; returns nil if invalid.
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

// fitRequired normalizes the required property list, deduplicating entries and merging
// draft-03 required flags lifted from properties.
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

// fitDependencies normalizes dependentRequired or dependencies maps; returns nil if invalid.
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

// distinct returns unique string elements from list.
func distinct(list []any) []any {
	out := []any{}
	for _, item := range list {
		if _, ok := item.(string); ok && !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

// listOf converts a slice or JSON-encoded array into []any and reports whether it is non-nil.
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

// isNull reports whether value encodes to JSON null.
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

// plain round-trips arbitrary Go values through JSON to normalize structs and typed slices/maps.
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
