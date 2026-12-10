package transport

import (
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// tools prepares request tool definitions by aliasing reserved names and simplifying schemas after model schema refusals.
func (c *client) tools(p *prepared, tools []map[string]any) ([]map[string]any, map[string]string) {
	if len(tools) == 0 {
		return nil, nil
	}
	tools, aliases := transport.Reserved(tools, slices.Concat(p.spec.ReservedTools, p.hosted.ReservedTools))
	if remedy, ok := p.call.Facts.Remedy(transport.FieldToolSchema); ok && remedy.Kind == provider.RemedyOff {
		repaired := make([]map[string]any, 0, len(tools))
		for _, tool := range tools {
			if _, ok := tool["function"].(map[string]any); !ok {
				repaired = append(repaired, tool)
				continue
			}
			repaired = append(repaired, withFunction(tool, func(function map[string]any) {
				function["parameters"] = plainParameters(function["parameters"])
			}))
		}
		tools = repaired
	}
	return tools, aliases
}

// withFunction clones tool and applies change to a cloned copy of its function object.
func withFunction(tool map[string]any, change func(map[string]any)) map[string]any {
	copied := maps.Clone(tool)
	function, _ := tool["function"].(map[string]any)
	function = maps.Clone(function)
	if function == nil {
		function = map[string]any{}
	}
	change(function)
	copied["function"] = function
	return copied
}

var (
	schemaMaps    = []string{"properties", "patternProperties", "$defs", "definitions"}
	schemaLists   = []string{"anyOf", "oneOf", "allOf", "prefixItems"}
	schemaNodes   = []string{"items", "contains", "not", "additionalProperties", "propertyNames", "if", "then", "else"}
	scalarSchemas = []string{"string", "integer", "number", "boolean"}
)

// plainParameters returns a deep copy of parameters normalized into a plain JSON object schema.
func plainParameters(parameters any) map[string]any {
	object, ok := transport.DeepCopy(parameters).(map[string]any)
	if !ok {
		return map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}}
	}
	repaired, _ := plainRepair(object).(map[string]any)
	repaired["type"] = "object"
	if _, ok := repaired["properties"]; !ok {
		repaired["properties"] = map[string]any{}
	}
	return plainRequired(repaired)
}

// plainRepair simplifies a schema node by collapsing nullable unions, filling missing types, dropping empty enums, and normalizing object required lists.
func plainRepair(node any) any {
	switch n := node.(type) {
	case []any:
		out := make([]any, len(n))
		for i, item := range n {
			out[i] = plainRepair(item)
		}
		return out
	case map[string]any:
		repaired := map[string]any{}
		for key, value := range n {
			_, isMap := value.(map[string]any)
			_, isList := value.([]any)
			switch {
			case slices.Contains(schemaMaps, key) && isMap:
				sub := map[string]any{}
				for name, child := range value.(map[string]any) {
					sub[name] = plainRepair(child)
				}
				repaired[key] = sub
			case slices.Contains(schemaLists, key) && isList, slices.Contains(schemaNodes, key) && isMap:
				repaired[key] = plainRepair(value)
			default:
				repaired[key] = value
			}
		}
		if anyOf, ok := repaired["anyOf"].([]any); ok {
			delete(repaired, "type")
			var branches []any
			for _, branch := range anyOf {
				object, ok := branch.(map[string]any)
				if !ok {
					continue
				}
				if kind, _ := object["type"].(string); kind == "null" {
					continue
				}
				branches = append(branches, branch)
			}
			switch {
			case len(branches) == 0 || len(branches) == len(anyOf):
				return repaired
			case len(branches) > 1:
				repaired["anyOf"] = branches
				return repaired
			}
			delete(repaired, "anyOf")
			if only, ok := branches[0].(map[string]any); ok {
				maps.Copy(repaired, only)
			}
		}
		delete(repaired, "nullable")
		if _, ref := repaired["$ref"]; !ref {
			plainType(repaired)
		}
		if enum, ok := repaired["enum"].([]any); ok && slices.Contains(scalarSchemas, transport.Text(repaired["type"])) {
			var cleaned []any
			for _, value := range enum {
				if value != nil && value != "" {
					cleaned = append(cleaned, value)
				}
			}
			if len(cleaned) > 0 {
				repaired["enum"] = cleaned
			} else {
				delete(repaired, "enum")
			}
		}
		if transport.Text(repaired["type"]) == "object" {
			return plainRequired(repaired)
		}
		return repaired
	}
	return node
}

// plainRequired filters node's required list to defined properties, defaulting to an empty slice.
func plainRequired(node map[string]any) map[string]any {
	properties, hasProperties := node["properties"].(map[string]any)
	required, ok := node["required"].([]any)
	if !ok {
		node["required"] = []any{}
		return node
	}
	if hasProperties {
		kept := []any{}
		for _, name := range required {
			if s, ok := name.(string); ok {
				if _, in := properties[s]; in {
					kept = append(kept, s)
				}
			}
		}
		node["required"] = kept
	}
	return node
}

// plainType infers and assigns a concrete JSON schema type when missing or nullable-list typed.
func plainType(node map[string]any) {
	if list, ok := node["type"].([]any); ok {
		concrete := "string"
		for _, t := range list {
			if s, ok := t.(string); ok && s != "" && s != "null" {
				concrete = s
				break
			}
		}
		node["type"] = concrete
		return
	}
	if t, present := node["type"]; present && t != nil && t != "" {
		return
	}
	has := func(keys ...string) bool {
		return slices.ContainsFunc(keys, func(key string) bool { _, ok := node[key]; return ok })
	}
	switch {
	case has("properties", "required", "additionalProperties"):
		node["type"] = "object"
		return
	case has("items", "prefixItems"):
		node["type"] = "array"
		return
	}
	if enum, ok := node["enum"].([]any); ok && len(enum) > 0 {
		switch value := enum[0].(type) {
		case bool:
			node["type"] = "boolean"
		case float64:
			if value == float64(int64(value)) {
				node["type"] = "integer"
			} else {
				node["type"] = "number"
			}
		default:
			node["type"] = "string"
		}
		return
	}
	if has("if", "then", "else") {
		return
	}
	node["type"] = "string"
}

// unaliased maps a sent tool alias back to the original tool name.
func (p *prepared) unaliased(name string) string {
	if original, ok := p.aliases[name]; ok {
		return original
	}
	return name
}
