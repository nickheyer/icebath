package schema

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"
)

// Keys of the OpenAPI subset Gemini's parameters field takes
var geminiKeys = []string{"type", "format", "title", "description", "nullable", "enum", "maxItems", "minItems", "properties", "required",
	"minProperties", "maxProperties", "minLength", "maxLength", "pattern", "example", "anyOf", "propertyOrdering", "default", "items", "minimum",
	"maximum"}

// Keys that belong on a branch of a type union, by the branch's type
var structural = map[string][]string{"array": {"items", "minItems", "maxItems"}, "object": {"properties", "required", "minProperties",
	"maxProperties", "propertyOrdering"}}

// Enum entry as the text Gemini takes, false for one that is dropped
func enumText(item any) (string, bool) {
	switch v := item.(type) {
	case bool:
		return strconv.FormatBool(v), true
	case string:
		return v, true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return "", false
		}
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case json.Number:
		return v.String(), true
	}
	return "", false
}

// Schema kept to the subset Gemini's parameters field takes, its type unions as anyOf branches with their own constraints, enums of numbers
// and booleans as text, required naming only properties it has; read as JSON reads it back, so a list of any Go type, such as an enum of
// integers a tool builds, is seen as the list it is
func Gemini(schema any) map[string]any {
	m, ok := copyOf(schema).(map[string]any)
	if !ok {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if cleaned := gemini(m); len(cleaned) > 0 {
		return cleaned
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

// One schema kept to Gemini's subset
func gemini(m map[string]any) map[string]any {
	cleaned := map[string]any{}
	for key, value := range m {
		if !slices.Contains(geminiKeys, key) {
			continue
		}
		switch key {
		case "properties":
			if props, ok := value.(map[string]any); ok {
				out := map[string]any{}
				for name, prop := range props {
					sub, _ := prop.(map[string]any)
					out[name] = gemini(sub)
				}
				cleaned[key] = out
			}
		case "items":
			sub, _ := value.(map[string]any)
			cleaned[key] = gemini(sub)
		case "anyOf":
			if list, ok := value.([]any); ok {
				var out []any
				for _, item := range list {
					if sub, ok := item.(map[string]any); ok {
						out = append(out, gemini(sub))
					}
				}
				cleaned[key] = out
			}
		default:
			cleaned[key] = value
		}
	}
	types, union := cleaned["type"].([]any)
	if union {
		delete(cleaned, "type")
		unionTypes(types, cleaned)
	}
	if enum, ok := cleaned["enum"].([]any); ok {
		if kind, _ := cleaned["type"].(string); union || kind == "integer" || kind == "number" || kind == "boolean" {
			seen := map[string]bool{}
			texts := []any{}
			for _, v := range enum {
				if s, keep := enumText(v); keep && !seen[s] {
					seen[s] = true
					texts = append(texts, s)
				}
			}
			if len(texts) > 0 {
				cleaned["enum"] = texts
			} else {
				delete(cleaned, "enum")
			}
		}
	}
	if required, ok := cleaned["required"].([]any); ok {
		props, _ := cleaned["properties"].(map[string]any)
		valid := []any{}
		for _, name := range required {
			if s, ok := name.(string); ok && props[s] != nil {
				valid = append(valid, s)
			}
		}
		if len(valid) == 0 {
			delete(cleaned, "required")
		} else {
			cleaned["required"] = valid
		}
	}
	return cleaned
}

// A type union folded into one type or into anyOf branches, each with the constraints of its own type, nullable for a null member
func unionTypes(types []any, cleaned map[string]any) {
	null := false
	var kinds []string
	for _, t := range types {
		if s, ok := t.(string); ok {
			if s == "null" {
				null = true
			} else {
				kinds = append(kinds, s)
			}
		}
	}
	switch len(kinds) {
	case 0:
		cleaned["type"] = "object"
		if null {
			cleaned["type"] = "null"
		}
	case 1:
		cleaned["type"] = kinds[0]
	default:
		moved := map[string]any{}
		for _, kind := range []string{"array", "object"} {
			for _, key := range structural[kind] {
				if v, ok := cleaned[key]; ok {
					moved[key] = v
					delete(cleaned, key)
				}
			}
		}
		var branches []any
		for _, kind := range kinds {
			branch := map[string]any{"type": kind}
			if outer, ok := cleaned["anyOf"]; ok {
				branch["anyOf"] = outer
			}
			for _, key := range structural[kind] {
				if v, ok := moved[key]; ok {
					branch[key] = v
				}
			}
			branches = append(branches, gemini(branch))
		}
		cleaned["anyOf"] = branches
	}
	if null {
		cleaned["nullable"] = true
	}
}

// Same document refs a schema may expand before inlining gives up
const refExpansions = 256

// Full JSON schema with its $schema dropped, its local refs put in place and an object at its root, as Gemini's parametersJsonSchema and
// responseJsonSchema take it; kept as it is, but for $schema, when a ref can't be put in place
func Inlined(parameters map[string]any) map[string]any {
	if len(parameters) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	schema := copyOf(parameters).(map[string]any)
	delete(schema, "$schema")
	budget := refExpansions
	inlined, err := inlineRefs(schema, schema, &budget, nil)
	if err != nil {
		log.Debug().Msg("A tool's schema is sent with its $ref kept, as it could not be put in place: " + err.Error())
		return schema
	}
	schema = inlined.(map[string]any)
	delete(schema, "$defs")
	delete(schema, "definitions")
	if len(schema) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if schema["type"] == "object" && schema["properties"] == nil {
		schema["properties"] = map[string]any{}
	}
	return schema
}

// Value as JSON reads it back
func copyOf(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if json.Unmarshal(raw, &out) != nil {
		return v
	}
	return out
}

// Schema a same document ref points at, nil for one that points at none
func resolve(root map[string]any, ref string) map[string]any {
	if !strings.HasPrefix(ref, "#/") {
		return nil
	}
	var node any = root
	for _, raw := range strings.Split(ref[2:], "/") {
		m, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		next, ok := m[strings.ReplaceAll(strings.ReplaceAll(raw, "~1", "/"), "~0", "~")]
		if !ok {
			return nil
		}
		node = next
	}
	out, _ := node.(map[string]any)
	return out
}

// Schema with its same document refs put in place, failing on one that doesn't resolve, one that refers to itself, or too many
func inlineRefs(node any, root map[string]any, budget *int, stack []string) (any, error) {
	switch t := node.(type) {
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			x, err := inlineRefs(item, root, budget, stack)
			if err != nil {
				return nil, err
			}
			out[i] = x
		}
		return out, nil
	case map[string]any:
		ref, isRef := t["$ref"].(string)
		if !isRef {
			out := map[string]any{}
			for k, v := range t {
				x, err := inlineRefs(v, root, budget, stack)
				if err != nil {
					return nil, err
				}
				out[k] = x
			}
			return out, nil
		}
		if slices.Contains(stack, ref) {
			return nil, fmt.Errorf("circular $ref %q", ref)
		}
		if *budget--; *budget < 0 {
			return nil, fmt.Errorf("$ref expansion budget exhausted")
		}
		target := resolve(root, ref)
		if target == nil {
			return nil, fmt.Errorf("unresolvable $ref %q", ref)
		}
		inlined, err := inlineRefs(target, root, budget, append(slices.Clone(stack), ref))
		if err != nil {
			return nil, err
		}
		siblings := map[string]any{}
		for k, v := range t {
			if k != "$ref" {
				siblings[k] = v
			}
		}
		if len(siblings) == 0 {
			return inlined, nil
		}
		resolved, err := inlineRefs(siblings, root, budget, stack)
		if err != nil {
			return nil, err
		}
		merged := copyOf(inlined).(map[string]any)
		for k, v := range resolved.(map[string]any) {
			merged[k] = v
		}
		return merged, nil
	}
	return node, nil
}

// Keywords of a JSON schema a llama.cpp server, or xAI's Responses API, may fail to turn into a grammar: regular expressions and named
// formats
var ungrammatical = map[string]bool{"pattern": true, "format": true, "patternProperties": true}

// Keywords whose value maps names to schemas, whose names are kept whatever they are
var named = map[string]bool{"properties": true, "$defs": true, "definitions": true, "dependentSchemas": true}

// Keywords whose value is one schema, and those whose value is a list of them
var (
	single = map[string]bool{"items": true, "additionalProperties": true, "not": true, "if": true, "then": true, "else": true,
		"contains": true, "propertyNames": true, "additionalItems": true, "unevaluatedProperties": true, "unevaluatedItems": true}
	several = map[string]bool{"allOf": true, "anyOf": true, "oneOf": true, "prefixItems": true}
)

// A copy of a schema without the keywords a grammar can't take at any depth, and whether it held any: what is sent again to a llama.cpp
// server that refused a schema it could not turn into a grammar, and always to xAI's Responses API; the schema given left as it was
func Plain(schema map[string]any) (map[string]any, bool) {
	return walked(schema, func(key string, _ any) bool { return ungrammatical[key] })
}

// A copy of a schema without each enum one of whose values holds a slash at any depth, which xAI's Responses API fails to compile into a
// grammar, and whether it held any; the schema given left as it was
func Slashless(schema map[string]any) (map[string]any, bool) {
	return walked(schema, func(key string, value any) bool {
		if key != "enum" {
			return false
		}
		list, _ := value.([]any)
		return slices.ContainsFunc(list, func(item any) bool {
			text, ok := item.(string)
			return ok && strings.Contains(text, "/")
		})
	})
}

// A copy of a schema without the keywords leave says go, at any depth of its schemas, and whether any went; data is never walked into
func walked(node map[string]any, leave func(key string, value any) bool) (map[string]any, bool) {
	out := make(map[string]any, len(node))
	changed := false
	for key, value := range node {
		switch {
		case leave(key, value):
			changed = true
			continue
		case named[key]:
			if schemas, ok := value.(map[string]any); ok {
				copied := make(map[string]any, len(schemas))
				for name, inner := range schemas {
					copied[name] = inner
					if schema, ok := inner.(map[string]any); ok {
						kept, did := walked(schema, leave)
						copied[name], changed = kept, changed || did
					}
				}
				out[key] = copied
				continue
			}
		case single[key]:
			if schema, ok := value.(map[string]any); ok {
				kept, did := walked(schema, leave)
				out[key], changed = kept, changed || did
				continue
			}
		case several[key]:
			if list, ok := value.([]any); ok {
				copied := make([]any, len(list))
				for i, inner := range list {
					copied[i] = inner
					if schema, ok := inner.(map[string]any); ok {
						kept, did := walked(schema, leave)
						copied[i], changed = kept, changed || did
					}
				}
				out[key] = copied
				continue
			}
		}
		out[key] = value
	}
	return out, changed
}
