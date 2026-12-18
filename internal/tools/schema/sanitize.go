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

// Property key constraints the Messages format and the gateways in front of servers enforce.
var (
	keyPattern  = lazyRegexp(`^[a-zA-Z0-9_.-]{1,64}$`)
	keyBadChars = lazyRegexp(`[^a-zA-Z0-9_.-]`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Sanitizer keyword classifications.
var (
	// Union keywords that can collapse to a single non-null branch, plus metadata copied onto that branch.
	nullUnions = []string{"anyOf", "oneOf"}
	unionMeta  = []string{"title", "description", "default", "examples"}
	// Bare type strings converted into type schemas.
	bareTypes = []string{"object", "string", "number", "integer", "boolean", "array", "null"}
	// Keywords containing non-schema data lists.
	dataLists = []string{"required", "enum", "examples", "dependentRequired"}
	// Keywords mapping names to subschemas.
	schemaMaps = []string{"properties", "$defs", "definitions", "patternProperties", "dependentSchemas"}
	// Keywords containing a subschema or list of subschemas.
	schemaChildren = []string{"items", "additionalItems", "additionalProperties", "unevaluatedItems",
		"unevaluatedProperties", "contains", "propertyNames", "not", "if", "then", "else",
		"anyOf", "oneOf", "allOf", "prefixItems"}
	// Sibling keywords some strict servers reject alongside $ref.
	refSiblings = []string{"default"}
	// Top-level combinators rejected by strict providers.
	topForbidden = []string{"allOf", "anyOf", "oneOf", "enum", "not"}
)

// emptyObject returns a default empty object schema.
func emptyObject() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}}
}

// Key sanitizes a property name to [a-zA-Z0-9_.-] (max 64 chars), defaulting to "param".
func Key(key string) string {
	out := keyBadChars().ReplaceAllString(key, "_")
	if len(out) > 64 {
		out = out[:64]
	}
	if out == "" {
		return "param"
	}
	return out
}

// Renames computes deterministic collision-free renames for invalid property keys.
func Renames(properties any) map[string]string {
	props, _ := properties.(map[string]any)
	renames := map[string]string{}
	taken := map[string]bool{}
	keys := slices.Sorted(maps.Keys(props))
	keyShape := keyPattern()
	for _, key := range keys {
		if keyShape.MatchString(key) {
			taken[key] = true
		}
	}
	for _, key := range keys {
		if keyShape.MatchString(key) {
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

// Sanitize returns a deep copy of parameters normalized for all model providers.
// It sanitizes property keys, expands bare type names and type lists, lifts draft-03 required
// flags, collapses nullable unions, drops top-level forbidden combinators, and strips $ref siblings.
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

// asMap converts value to map[string]any directly or via JSON round-trip.
func asMap(value any) (map[string]any, bool) {
	if m, ok := value.(map[string]any); ok {
		return m, m != nil
	}
	m, ok := plain(value).(map[string]any)
	return m, ok && m != nil
}

// clone deep-copies a JSON value and converts []string slices to []any.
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

// rewrite applies fn bottom-up across all map nodes in a schema tree.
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

// sanitizeNode normalizes a schema fragment.
func sanitizeNode(node any) any {
	switch v := node.(type) {
	case string:
		if slices.Contains(bareTypes, v) {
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

// sanitizeMap normalizes a schema object, renaming invalid property keys and filtering required fields.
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
		case slices.Contains(schemaMaps, key) && isMap:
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
		case slices.Contains(dataLists, key):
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
		case slices.Contains(schemaChildren, key):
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

// cmpOr returns a if non-empty, otherwise b.
func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// isList reports whether value is []any or []string.
func isList(value any) bool {
	switch value.(type) {
	case []any, []string:
		return true
	}
	return false
}

// listed converts []any or []string to []any.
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

// typeArray converts a type array into a single type or an anyOf union, setting nullable for "null".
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

// stripRefSiblings removes unsupported sibling keywords alongside $ref.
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

// nullBranch reports whether item is a {"type": "null"} schema.
func nullBranch(item any) bool {
	m, ok := asMap(item)
	if !ok {
		return false
	}
	kind, _ := m["type"].(string)
	return kind == "null"
}

// carryMeta copies union metadata onto replacement when not already present.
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

// StripNullableUnions collapses two-branch nullable unions into the non-null branch.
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

// constType returns the JSON type of a constant-only union branch, or "".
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

// floatType returns "integer" for whole numbers and "number" otherwise.
func floatType(v float64) string {
	if math.Trunc(v) == v && !math.IsInf(v, 0) {
		return "integer"
	}
	return "number"
}

// CollapseConstUnions converts homogeneous constant-only unions into typed enum schemas.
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

// legacyDefinitions migrates draft-07 "definitions" and "#/definitions/" refs to "$defs".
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

// danglingRefs removes external or unresolvable $ref pointers while preserving sibling keywords.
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

// points resolves a document-local JSON pointer against root.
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

// Made contains the normalized tool parameter schema and any validation failure reason.
type Made struct {
	Parameters map[string]any
	Unfit      string
}

// Make runs the full schema normalization pipeline (fit, const-union collapse, $defs migration,
// sanitize, dangling $ref removal, and JSON Schema validation). Invalid schemas fall back to
// stripping patterns/formats or an unconstrained object schema with Unfit set.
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

// Definitions normalizes all tool parameter schemas and returns an updated slice (only cloning
// when changed) plus a map of tool names to validation error messages.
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

// sameJSON reports whether a and b serialize to identical JSON.
func sameJSON(a, b any) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	return err == nil && bytes.Equal(left, right)
}

// Cache of validated schema digests.
var checked sync.Map

// Maximum cached validation results before clearing.
const checkedMost = 4096

// Entry count for the validation cache.
var checkedCount struct {
	sync.Mutex
	n int
}

// unfetched blocks external schema fetches during validation.
type unfetched struct{}

func (unfetched) Load(address string) (any, error) {
	return nil, errors.New(address + " cannot be fetched: tool schemas cannot reference external URLs")
}

// Check validates schema against JSON Schema without fetching external references.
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

// compiled validates serialized schema JSON using the latest JSON Schema draft without external fetches.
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
