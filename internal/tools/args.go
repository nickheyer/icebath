package tools

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Root keywords under which properties and required no longer enumerate a tool's argument set.
var openRoots = []string{"anyOf", "oneOf", "allOf", "$ref", "patternProperties"}

// strays names the arguments a built-in call carried that its schema does not declare, with the declared names the warning lists.
type strays struct {
	names []string
	valid string
}

// builtin reports whether def ships with icebath, as opposed to a tool an MCP server or an installed extension provides.
func (d Def) builtin() bool { return d.MCP == "" && d.Extension == "" }

// checkArgs refuses a call that breaks the promise its tool's schema makes and records the undeclared names a built-in call carried.
//
// A third-party schema that closes the object (additionalProperties: false) refuses names it does not declare, because servers that
// advertise that form often strip unknown keys silently and a wrapped or misspelled call would come back as a default success. Other
// third-party schemas and open or union-shaped ones are not judged further, since their properties are no promise about what the
// handler takes. On a built-in tool whose schema enumerates its arguments, a required argument the served schema declares is refused
// when absent, unless the handler answers that absence itself (Def.Guides) or the call carries an argument only the handler
// understands (Def.Accepts); the call still runs with undeclared names, and its result says which names were not parameters.
func checkArgs(def Def, call *Call, served map[string]any) error {
	call.strays = nil
	if !def.builtin() {
		if refusal := closedRefusal(def, call.Args, served); refusal != "" {
			return refusalError(refusal)
		}
		return nil
	}
	if !enumerates(def.Schema) {
		return nil
	}
	properties := servedProperties(def, served)
	valid := validNames(properties)
	offered, _ := served["properties"].(map[string]any)
	if !slices.ContainsFunc(def.Accepts, func(key string) bool { _, ok := call.Args[key]; return ok }) {
		var missing []string
		for _, name := range stringsOf(served["required"]) {
			// Only required names the served properties declare are enforced, matching the sanitized schema the model saw.
			if _, declared := offered[name]; !declared || slices.Contains(def.Guides, name) {
				continue
			}
			if _, ok := call.Args[name]; !ok {
				missing = append(missing, withChoices(name, properties))
			}
		}
		if len(missing) > 0 {
			return refusalError(fmt.Sprintf("%s is missing required argument(s): %s. The tool was NOT invoked. Valid parameters: %s.", def.Name,
				strings.Join(missing, ", "), valid))
		}
	}
	var unknown []string
	for key := range call.Args {
		if _, declared := properties[key]; !declared && !slices.Contains(def.Accepts, key) {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		call.strays = &strays{names: unknown, valid: valid}
	}
	return nil
}

// refusalError carries a model-facing argument refusal as an error value.
type refusalError string

func (e refusalError) Error() string { return string(e) }

// enumerates reports whether a registered schema's parameters list every argument the tool takes: a non-empty properties object
// with no additionalProperties allowance and no root keyword that opens the argument set.
func enumerates(registered map[string]any) bool {
	parameters, _ := registered["parameters"].(map[string]any)
	properties, _ := parameters["properties"].(map[string]any)
	if len(properties) == 0 || jsonx.Truthy(parameters["additionalProperties"]) {
		return false
	}
	return !slices.ContainsFunc(openRoots, func(key string) bool { _, ok := parameters[key]; return ok })
}

// servedProperties merges the registered properties with the served ones, so a name either side declares counts as a parameter.
func servedProperties(def Def, served map[string]any) map[string]any {
	registered, _ := def.Schema["parameters"].(map[string]any)
	base, _ := registered["properties"].(map[string]any)
	live, _ := served["properties"].(map[string]any)
	if def.Dynamic == nil || len(base) == 0 {
		return live
	}
	merged := maps.Clone(base)
	maps.Copy(merged, live)
	return merged
}

// closedRefusal returns the refusal for argument names a third-party schema that closes the object does not declare, or "".
func closedRefusal(def Def, args map[string]any, served map[string]any) string {
	registered, _ := def.Schema["parameters"].(map[string]any)
	if registered == nil || len(args) == 0 {
		return ""
	}
	// An omitted properties object declares no arguments, while a malformed one is left alone.
	properties := map[string]any{}
	if raw, present := registered["properties"]; present {
		declared, ok := raw.(map[string]any)
		if !ok {
			return ""
		}
		properties = declared
	}
	if closed, ok := registered["additionalProperties"].(bool); !ok || closed {
		return ""
	}
	if slices.ContainsFunc(openRoots, func(key string) bool { _, ok := registered[key]; return ok }) {
		return ""
	}
	unknown := undeclared(args, properties)
	if len(unknown) > 0 && def.Dynamic != nil {
		// A name the served schema adds was offered to the model, so it is never refused.
		live, _ := served["properties"].(map[string]any)
		properties = maps.Clone(properties)
		maps.Copy(properties, live)
		unknown = undeclared(args, properties)
	}
	if len(unknown) == 0 {
		return ""
	}
	valid := validNames(properties)
	if valid == "" {
		valid = "none"
	}
	unwrap := ""
	if slices.Contains(unknown, "arguments") {
		unwrap = ` Do not wrap the arguments in an "arguments" field (that shape is only for tool_call); pass each one at the top level.`
	}
	return fmt.Sprintf("%s: not a parameter of %s. The tool was NOT invoked. Valid parameters: %s.%s", strings.Join(unknown, ", "), def.Name,
		valid, unwrap)
}

// undeclared returns the sorted argument names properties does not declare.
func undeclared(args, properties map[string]any) []string {
	var out []string
	for key := range args {
		if _, ok := properties[key]; !ok {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// validNames joins the declared parameter names in sorted order.
func validNames(properties map[string]any) string {
	return strings.Join(slices.Sorted(maps.Keys(properties)), ", ")
}

// withChoices returns key followed by its allowed values when the schema enumerates them.
func withChoices(key string, properties map[string]any) string {
	spec, _ := properties[key].(map[string]any)
	var texts []string
	switch choices := spec["enum"].(type) {
	case []string:
		texts = choices
	case []any:
		for _, choice := range choices {
			texts = append(texts, jsonx.Text(choice))
		}
	}
	if len(texts) == 0 {
		return key
	}
	return key + " (one of: " + strings.Join(texts, ", ") + ")"
}

// flagStrays names the undeclared arguments of a built-in call in the _warning field of a JSON-object result. Any other result,
// a structured warning the tool wrote itself, or a warning that already names them is returned unchanged.
func flagStrays(result, name string, s *strays) string {
	if s == nil || len(s.names) == 0 {
		return result
	}
	decoded, err := jsonx.Decode([]byte(result))
	payload, ok := decoded.(*jsonx.Object)
	if err != nil || !ok {
		return result
	}
	warning := fmt.Sprintf("%s: not a parameter of %s and was probably ignored. Valid parameters: %s.", strings.Join(s.names, ", "), name, s.valid)
	if previous := payload.Value("_warning"); jsonx.Truthy(previous) {
		text, isText := previous.(string)
		if !isText || strings.Contains(text, warning) {
			return result
		}
		warning = text + "\n" + warning
	}
	payload.Set("_warning", warning)
	data, err := jsonx.Encode(payload)
	if err != nil {
		return result
	}
	return string(data)
}
