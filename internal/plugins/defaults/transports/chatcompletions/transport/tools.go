package transport

import (
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Tools of the request shaped for the route: those whose names the kind keeps for its own sent under other names, and their schemas in the
// plain subset once the provider refused the full schemas for the model. With the names sent mapped to their own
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

// Copy of a tool with its function changed, the original left as it was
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

// Parameters of a tool in the plain subset of JSON schema, an object always. The original left as it was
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

// One schema node rewritten into the plain subset: nullable unions collapsed, a type filled in where it is missing, empty enum values
// dropped and object nodes given their required list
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

// Object node whose required list names only properties it has, an empty one when it had none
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

// Type of a node that has none, told from what it holds: an object, an array, its enum values, otherwise a string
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

// Name a tool call came back under, as the agent knows the tool
func (p *prepared) unaliased(name string) string {
	if original, ok := p.aliases[name]; ok {
		return original
	}
	return name
}
