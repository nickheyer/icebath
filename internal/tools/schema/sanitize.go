package schema

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Property keys every provider takes: Anthropic and the gateways before it refuse others
var (
	keyPattern  = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)
	keyBadChars = regexp.MustCompile(`[^a-zA-Z0-9_.-]`)
)

// Keywords as the sanitizer reads them
var (
	// Unions a null branch collapses out of, and what the outer union carries onto the branch that stays
	nullUnions = []string{"anyOf", "oneOf"}
	unionMeta  = []string{"title", "description", "default", "examples"}
	// Names of types a bare string stands for a schema of
	bareTypes = map[string]bool{"object": true, "string": true, "number": true, "integer": true, "boolean": true, "array": true, "null": true}
	// Keywords whose value is a list of data, never of schemas
	dataLists = map[string]bool{"required": true, "enum": true, "examples": true, "dependentRequired": true}
	// Keywords whose value maps names to schemas
	schemaMaps = map[string]bool{"properties": true, "$defs": true, "definitions": true, "patternProperties": true, "dependentSchemas": true}
	// Keywords whose value is a schema or a list of them
	schemaChildren = map[string]bool{"items": true, "additionalItems": true, "additionalProperties": true, "unevaluatedItems": true,
		"unevaluatedProperties": true, "contains": true, "propertyNames": true, "not": true, "if": true, "then": true, "else": true,
		"anyOf": true, "oneOf": true, "allOf": true, "prefixItems": true}
	// Keywords Fireworks refuses beside $ref
	refSiblings = []string{"default"}
	// Combinators Codex refuses at the top of the parameters
	topForbidden = []string{"allOf", "anyOf", "oneOf", "enum", "not"}
)

// Parameters of a tool that takes nothing, or whose schema could not be read as one
func emptyObject() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}}
}

// Property key as every provider takes it: each character outside letters, digits, underscore, dot and dash made an underscore, cut to
// 64, param when nothing is left
func Key(key string) string {
	out := keyBadChars.ReplaceAllString(key, "_")
	if len(out) > 64 {
		out = out[:64]
	}
	if out == "" {
		return "param"
	}
	return out
}

// Renames the sanitizer makes of the keys of a properties map, each key it renames by the key it is sent as: keys taken in sorted order, a
// key that clashes with one taken given _2, _3 and on, cut to stay within 64; the rule a call of the tool is read back through
func Renames(properties any) map[string]string {
	props, _ := properties.(map[string]any)
	renames := map[string]string{}
	taken := map[string]bool{}
	keys := slices.Sorted(maps.Keys(props))
	for _, key := range keys {
		if keyPattern.MatchString(key) {
			taken[key] = true
		}
	}
	for _, key := range keys {
		if keyPattern.MatchString(key) {
			continue
		}
		base := Key(key)
		candidate := base
		for i := 2; taken[candidate]; i++ {
			suffix := fmt.Sprintf("_%d", i)
			candidate = base[:min(64-len(suffix), len(base))] + suffix
		}
		taken[candidate] = true
		renames[key] = candidate
	}
	return renames
}

// Parameters of a tool as alpha's sanitizer sends them: a copy, the parameters given left as they are. Property keys every provider takes,
// with suffixes where two clash and required following them. A bare type name where a schema belongs made the schema of that type, and
// any other text the empty object. A list of types made one type, or an anyOf of one type each, null making it nullable. A property that
// says it is required with a flag of its own, as JSON schema's third draft did, named in its object's required. An object given its
// properties and a required naming only those. Then at the top an object with properties and required, a union of one branch and null
// collapsed into that branch marked nullable, the combinators strict providers refuse there dropped, and default beside $ref dropped
// everywhere. What a schema holds as data, such as a const, a default, an example or the values of an enum, is left as it is
func Sanitize(parameters any) map[string]any {
	params, ok := asMap(parameters)
	if !ok {
		return emptyObject()
	}
	top, _ := sanitizeNode(params).(map[string]any)
	if top == nil {
		top = map[string]any{}
	}
	top["type"] = "object"
	if _, ok := asMap(top["properties"]); !ok {
		top["properties"] = map[string]any{}
	}
	if _, ok := top["required"].([]any); !ok {
		top["required"] = []any{}
	}
	collapsed, _ := StripNullableUnions(top, true).(map[string]any)
	for _, key := range topForbidden {
		delete(collapsed, key)
	}
	return stripRefSiblings(collapsed).(map[string]any)
}

// The value as a map, whether a map or anything JSON reads as one
func asMap(value any) (map[string]any, bool) {
	if m, ok := value.(map[string]any); ok {
		return m, m != nil
	}
	m, ok := plain(value).(map[string]any)
	return m, ok && m != nil
}

// Deep copy of a JSON value, lists of text made lists of values
func clone(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = clone(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = clone(item)
		}
		return out
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out
	case []map[string]any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = clone(item)
		}
		return out
	}
	return value
}

// Bottom up map over a schema tree: each map rebuilt after its children, then handed to the function, which returns what stands for it
func rewrite(node any, fn func(map[string]any) any) any {
	switch v := node.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = rewrite(item, fn)
		}
		return out
	case map[string]any:
		rebuilt := make(map[string]any, len(v))
		for k, item := range v {
			rebuilt[k] = rewrite(item, fn)
		}
		return fn(rebuilt)
	}
	return node
}

// One fragment of a schema sanitized
func sanitizeNode(node any) any {
	switch v := node.(type) {
	case string:
		if bareTypes[v] {
			if v == "object" {
				return emptyObject()
			}
			return map[string]any{"type": v}
		}
		return emptyObject()
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = sanitizeNode(item)
		}
		return out
	case []string:
		return sanitizeNode(clone(v))
	case map[string]any:
		return sanitizeMap(v)
	}
	if m, ok := asMap(node); ok {
		return sanitizeMap(m)
	}
	return node
}

// One map of a schema sanitized
func sanitizeMap(node map[string]any) map[string]any {
	propsIn, _ := asMap(node["properties"])
	renames := Renames(propsIn)
	out := map[string]any{}
	for _, key := range slices.Sorted(maps.Keys(node)) {
		value := node[key]
		_, isMap := asMap(value)
		switch {
		case key == "type" && isList(value):
			typeArray(listed(value), out)
		case schemaMaps[key] && isMap:
			named, _ := asMap(value)
			sub := map[string]any{}
			for _, name := range slices.Sorted(maps.Keys(named)) {
				given := name
				if key == "properties" {
					if renamed, ok := renames[name]; ok {
						given = renamed
					}
				}
				sub[given] = sanitizeNode(named[name])
			}
			out[key] = sub
		case key == "dependencies" && isMap:
			entries, _ := asMap(value)
			sub := map[string]any{}
			for name, entry := range entries {
				if _, isSchema := asMap(entry); isSchema {
					sub[name] = sanitizeNode(entry)
				} else {
					sub[name] = clone(entry)
				}
			}
			out[key] = sub
		case key == "items" || key == "additionalProperties":
			if _, flag := value.(bool); flag {
				out[key] = value
			} else {
				out[key] = sanitizeNode(value)
			}
		case dataLists[key]:
			if key == "required" {
				if _, flag := value.(bool); flag {
					continue
				}
				if len(renames) > 0 && isList(value) {
					list := listed(value)
					remapped := make([]any, len(list))
					for i, name := range list {
						if text, ok := name.(string); ok {
							if renamed, ok := renames[text]; ok {
								remapped[i] = renamed
								continue
							}
						}
						remapped[i] = name
					}
					out[key] = remapped
					continue
				}
			}
			out[key] = clone(value)
		case schemaChildren[key]:
			out[key] = sanitizeNode(value)
		default:
			out[key] = clone(value)
		}
	}
	if propsIn != nil {
		var lifted []string
		for _, name := range slices.Sorted(maps.Keys(propsIn)) {
			prop, ok := asMap(propsIn[name])
			if !ok {
				continue
			}
			if flag, ok := prop["required"].(bool); ok && flag {
				lifted = append(lifted, cmpOr(renames[name], name))
			}
		}
		if len(lifted) > 0 {
			required, _ := out["required"].([]any)
			merged := slices.Clone(required)
			for _, name := range lifted {
				if !slices.Contains(merged, any(name)) {
					merged = append(merged, name)
				}
			}
			out["required"] = merged
		}
	}
	if kind, _ := out["type"].(string); kind == "object" {
		props, ok := asMap(out["properties"])
		if !ok {
			props = map[string]any{}
			out["properties"] = props
		}
		filtered := []any{}
		if required, ok := out["required"].([]any); ok {
			for _, name := range required {
				if text, ok := name.(string); ok {
					if _, has := props[text]; has {
						filtered = append(filtered, text)
					}
				}
			}
		}
		out["required"] = filtered
	}
	return out
}

// The first of two texts that is not empty
func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Whether the value is a list
func isList(value any) bool {
	switch value.(type) {
	case []any, []string:
		return true
	}
	return false
}

// The value as a list of values
func listed(value any) []any {
	switch v := value.(type) {
	case []any:
		return v
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out
	}
	return nil
}

// A list of types made one type, an anyOf of one type each or null, nullable when null was among them
func typeArray(value []any, out map[string]any) {
	hasNull := false
	var others []string
	for _, item := range value {
		name, ok := item.(string)
		if !ok {
			continue
		}
		if name == "null" {
			hasNull = true
			continue
		}
		others = append(others, name)
	}
	switch len(others) {
	case 0:
		out["type"] = "object"
		if hasNull {
			out["type"] = "null"
		}
		return
	case 1:
		out["type"] = others[0]
	default:
		branches := make([]any, len(others))
		for i, name := range others {
			branches[i] = map[string]any{"type": name}
		}
		out["anyOf"] = branches
	}
	if hasNull {
		if _, has := out["nullable"]; !has {
			out["nullable"] = true
		}
	}
}

// Default dropped beside $ref everywhere, as Fireworks refuses that pairing
func stripRefSiblings(node any) any {
	return rewrite(node, func(out map[string]any) any {
		if _, ok := out["$ref"]; ok {
			for _, key := range refSiblings {
				delete(out, key)
			}
		}
		return out
	})
}

// Whether the branch of a union is the null type
func nullBranch(item any) bool {
	m, ok := asMap(item)
	if !ok {
		return false
	}
	kind, _ := m["type"].(string)
	return kind == "null"
}

// Metadata of the outer union carried onto the branch that stands for it where the branch has none, a default not beside a $ref when asked
func carryMeta(outer, replacement map[string]any, skipDefaultOnRef bool) {
	for _, key := range unionMeta {
		value, present := outer[key]
		if !present {
			continue
		}
		if _, has := replacement[key]; has {
			continue
		}
		if _, ref := replacement["$ref"]; skipDefaultOnRef && key == "default" && ref {
			continue
		}
		replacement[key] = value
	}
}

// Each anyOf or oneOf of one branch and null collapsed into that branch, marked nullable when asked, the union's metadata carried over
func StripNullableUnions(schema any, keepNullableHint bool) any {
	var collapse func(map[string]any) any
	collapse = func(stripped map[string]any) any {
		for _, key := range nullUnions {
			variants, ok := stripped[key].([]any)
			if !ok {
				continue
			}
			var others []any
			for _, item := range variants {
				if !nullBranch(item) {
					others = append(others, item)
				}
			}
			if len(others) == 1 && len(others) != len(variants) {
				replacement := map[string]any{}
				if m, ok := asMap(others[0]); ok {
					replacement = maps.Clone(m)
				}
				if keepNullableHint {
					if _, has := replacement["nullable"]; !has {
						replacement["nullable"] = true
					}
				}
				carryMeta(stripped, replacement, true)
				return rewrite(replacement, collapse)
			}
		}
		return stripped
	}
	return rewrite(schema, collapse)
}

// JSON type of a branch that is a constant alone, a title or a description beside it, empty for any other branch
func constType(branch any) string {
	m, ok := asMap(branch)
	if !ok {
		return ""
	}
	value, has := m["const"]
	if !has {
		return ""
	}
	for key := range m {
		switch key {
		case "const", "type", "title", "description":
		default:
			return ""
		}
	}
	kind := ""
	switch v := value.(type) {
	case bool:
		kind = "boolean"
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		kind = "integer"
	case float32:
		kind = floatType(float64(v))
	case float64:
		kind = floatType(v)
	case json.Number:
		kind = "integer"
		if strings.ContainsAny(v.String(), ".eE") {
			kind = "number"
		}
	case string:
		kind = "string"
	default:
		return ""
	}
	declared, has := m["type"]
	if !has {
		return kind
	}
	text, ok := declared.(string)
	switch {
	case !ok:
		return ""
	case text == kind:
		return kind
	case text == "number" && kind == "integer":
		return "number"
	}
	return ""
}

// Type of a number read from JSON: a whole one counts as an integer
func floatType(v float64) string {
	if math.Trunc(v) == v && !math.IsInf(v, 0) {
		return "integer"
	}
	return "number"
}

// Unions of constants of one type made an enum of them, the input left as it was: one null branch makes it nullable
func CollapseConstUnions(schema any) any {
	return rewrite(clone(schema), func(out map[string]any) any {
		for _, key := range nullUnions {
			variants, ok := out[key].([]any)
			if !ok || len(variants) == 0 {
				continue
			}
			var nulls, consts []any
			for _, item := range variants {
				m, _ := asMap(item)
				if _, constant := m["const"]; nullBranch(item) && !constant {
					nulls = append(nulls, item)
				} else {
					consts = append(consts, item)
				}
			}
			if len(nulls) > 1 || len(consts) == 0 {
				continue
			}
			kind, same := "", true
			for i, item := range consts {
				t := constType(item)
				if t == "" || i > 0 && t != kind {
					same = false
					break
				}
				kind = t
			}
			if !same {
				continue
			}
			enum := make([]any, len(consts))
			for i, item := range consts {
				m, _ := asMap(item)
				enum[i] = m["const"]
			}
			replacement := map[string]any{"type": kind, "enum": enum}
			if len(nulls) > 0 {
				replacement["nullable"] = true
			}
			carryMeta(out, replacement, false)
			return replacement
		}
		return out
	})
}

// Definitions under the legacy definitions moved to $defs, and the references to them following, the input left as it was
func legacyDefinitions(schema any) any {
	return rewrite(clone(schema), func(out map[string]any) any {
		if defs, ok := out["definitions"]; ok {
			if _, taken := out["$defs"]; !taken {
				out["$defs"] = defs
			}
			delete(out, "definitions")
		}
		if ref, ok := out["$ref"].(string); ok {
			if rest, legacy := strings.CutPrefix(ref, "#/definitions/"); legacy {
				out["$ref"] = "#/$defs/" + rest
			}
		}
		return out
	})
}

// References a schema can't follow taken out, so it stays one every provider takes and nothing is ever fetched: one to a schema outside
// it, and one inside it that points at nothing. What else the referring schema says stays
func danglingRefs(root map[string]any) map[string]any {
	out, _ := rewrite(root, func(node map[string]any) any {
		ref, ok := node["$ref"].(string)
		if !ok {
			return node
		}
		if !strings.HasPrefix(ref, "#") || points(root, ref) == nil {
			delete(node, "$ref")
		}
		return node
	}).(map[string]any)
	return out
}

// Schema a reference inside the document points at, nil when it points at none
func points(root map[string]any, ref string) any {
	pointer := strings.TrimPrefix(ref, "#")
	if pointer == "" {
		return root
	}
	var node any = root
	for _, token := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch v := node.(type) {
		case map[string]any:
			next, ok := v[token]
			if !ok {
				return nil
			}
			node = next
		default:
			return nil
		}
	}
	return node
}

// Parameters of a tool as the model is sent them, and why they could not be made valid, empty when they could
type Made struct {
	Parameters map[string]any
	Unfit      string
}

// Parameters of a tool made what the model is sent, the one pass every tool's schema goes through whoever registered the tool: fitted,
// unions of constants made enums, legacy definitions moved to $defs, sanitized as Sanitize does, references that can't be followed taken
// out, then checked with nothing fetched from outside. One that does not check is sent without its patterns and formats when that
// checks, otherwise as an object of any properties, with why
func Make(parameters any) Made {
	params, ok := asMap(parameters)
	if !ok {
		return Made{Parameters: emptyObject()}
	}
	fitted := Fit(params)
	made := danglingRefs(Sanitize(legacyDefinitions(CollapseConstUnions(fitted))))
	err := Check(made)
	if err == nil {
		return Made{Parameters: made}
	}
	if stripped, changed := Plain(made); changed && Check(stripped) == nil {
		return Made{Parameters: stripped}
	}
	open := emptyObject()
	if description, ok := made["description"].(string); ok {
		open["description"] = description
	}
	return Made{Parameters: open, Unfit: err.Error()}
}

// What the model is sent of the tools in the OpenAI shape, each tool's parameters as Make makes them: the list itself when every tool
// already was, otherwise a copy holding each tool that was as the very map it is. And the tools whose schema could not be made valid, by
// name with why
func Definitions(tools []map[string]any) ([]map[string]any, map[string]string) {
	fitted, _ := FitTools(tools)
	var out []map[string]any
	var unfit map[string]string
	for i, tool := range fitted {
		function, ok := tool["function"].(map[string]any)
		if !ok || function == nil {
			continue
		}
		parameters := function["parameters"]
		made := Make(parameters)
		if made.Unfit != "" {
			if unfit == nil {
				unfit = map[string]string{}
			}
			unfit[toolName(tool)] = made.Unfit
		}
		if sameJSON(made.Parameters, parameters) {
			continue
		}
		if out == nil {
			out = slices.Clone(fitted)
		}
		copied, inner := maps.Clone(tool), maps.Clone(function)
		inner["parameters"] = made.Parameters
		copied["function"] = inner
		out[i] = copied
	}
	if out == nil {
		return fitted, unfit
	}
	return out, unfit
}

// Whether two values read the same as JSON
func sameJSON(a, b any) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	return err == nil && bytes.Equal(left, right)
}

// Verdicts of schemas checked, by the digest of their JSON, so a schema sent with every message is compiled once
var checked sync.Map

// Most verdicts kept before they are all let go
const checkedMost = 4096

// How many verdicts are kept
var checkedCount struct {
	sync.Mutex
	n int
}

// Loader that loads nothing, so checking a schema never reaches outside it
type unfetched struct{}

func (unfetched) Load(address string) (any, error) {
	return nil, errors.New(address + " is not fetched because a tool schema can't reference outside addresses")
}

// Why the schema is no valid JSON schema, nil when it is one: compiled as the latest draft reads it, nothing loaded from elsewhere
func Check(schema map[string]any) error {
	data, err := json.Marshal(schema)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(data)
	if verdict, ok := checked.Load(digest); ok {
		if text, _ := verdict.(string); text != "" {
			return errors.New(text)
		}
		return nil
	}
	err = compiled(data)
	text := ""
	if err != nil {
		text = err.Error()
	}
	checkedCount.Lock()
	if checkedCount.n >= checkedMost {
		checked.Clear()
		checkedCount.n = 0
	}
	checkedCount.n++
	checkedCount.Unlock()
	checked.Store(digest, text)
	return err
}

// Whether the JSON of a schema compiles, read as the latest draft whatever draft it names, so no meta schema is ever looked for elsewhere
func compiled(data []byte) error {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if m, ok := doc.(map[string]any); ok {
		delete(m, "$schema")
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(unfetched{})
	if err := c.AddResource("parameters.json", doc); err != nil {
		return err
	}
	_, err = c.Compile("parameters.json")
	return err
}
