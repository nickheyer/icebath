package transport

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
)

// Prefix added when renaming user tools that collide with provider-reserved tool names.
const reservedPrefix = "icebath_"

// toolName extracts the tool name from either OpenAI function-wrapped or flat tool definitions.
func toolName(tool map[string]any) string {
	if function, ok := tool["function"].(map[string]any); ok {
		name, _ := function["name"].(string)
		return name
	}
	name, _ := tool["name"].(string)
	return name
}

// Reserved renames tools matching any name in reserved using icebath_<name> (with numeric suffix if needed)
// and returns the renamed slice plus an alias-to-original name map without mutating tools.
func Reserved(tools []map[string]any, reserved []string) ([]map[string]any, map[string]string) {
	aliases := map[string]string{}
	if len(tools) == 0 || len(reserved) == 0 {
		return tools, aliases
	}
	taken := map[string]bool{}
	for _, tool := range tools {
		taken[toolName(tool)] = true
	}
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		name := toolName(tool)
		if !slices.Contains(reserved, name) {
			out = append(out, tool)
			continue
		}
		alias := reservedPrefix + name
		for n := 2; taken[alias]; n++ {
			alias = fmt.Sprintf("%s%s_%d", reservedPrefix, name, n)
		}
		taken[alias] = true
		aliases[alias] = name
		out = append(out, Renamed(tool, alias))
	}
	return out, aliases
}

// Renamed returns a shallow copy of tool with its name set to name.
func Renamed(tool map[string]any, name string) map[string]any {
	copied := maps.Clone(tool)
	if function, ok := tool["function"].(map[string]any); ok {
		function = maps.Clone(function)
		function["name"] = name
		copied["function"] = function
		return copied
	}
	copied["name"] = name
	return copied
}

// CallID generates a deterministic tool call ID from name, arguments, and index when omitted by the provider.
func CallID(name, arguments string, index int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%d", name, arguments, index)))
	return "call_" + hex.EncodeToString(sum[:])[:12]
}
