package toolsearch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// literal reports whether key is a schema keyword containing literal data values rather than subschemas.
func literal(key string) bool {
	switch key {
	case "const", "default", "enum", "example", "examples":
		return true
	}
	return false
}

// Matches property names formatted with dot notation instead of bracket notation, compiled on first use.
var identifier = lazyRegexp(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Maximum rune length for a validation error detail before truncation.
const mostDetail = 600

// Printer used to format validation error messages in English, made on first use.
var printer = sync.OnceValue(func() *message.Printer { return message.NewPrinter(language.English) })

// Validate checks args against the tool's parameters schema and returns a JSON refusal string on failure, or "" if valid or if the schema uses external refs or fails to compile.
func Validate(name string, parameters, args map[string]any) string {
	return ValidateOwn(name, parameters, nil, args)
}

// ValidateOwn is Validate for a built-in tool whose handler applies the upper limits its registered parameters (own) state: a number
// above its maximum or a list longer than a variable length limit reaches the handler, which cuts or refuses it exactly as on a direct
// call. A number below its minimum, a list whose length is fixed, and a limit only the served schema states are still refused. Pass
// nil own for a third-party tool, whose schema describes an API that receives the value unchanged.
func ValidateOwn(name string, parameters, own, args map[string]any) string {
	if parameters == nil {
		return ""
	}
	var missing []string
	for _, field := range names(parameters["required"]) {
		if _, ok := args[field]; !ok {
			missing = append(missing, field)
		}
	}
	if len(missing) > 0 {
		return refusal(fmt.Sprintf("tool_call to '%s' is missing required argument(s): %s. The tool was NOT invoked.", name,
			strings.Join(missing, ", ")), "arguments", "required", parameters)
	}
	local := forLocal(parameters)
	if outside(local) {
		return ""
	}
	schema, err := compile(local)
	if err != nil {
		return ""
	}
	instance, err := instanceOf(args)
	if err != nil {
		return ""
	}
	var failed *jsonschema.ValidationError
	if !errors.As(schema.Validate(instance), &failed) {
		return ""
	}
	found := flatten(failed)
	if own != nil {
		found = slices.DeleteFunc(found, func(e *jsonschema.ValidationError) bool { return handled(e, local, own) })
	}
	best := bestMatch(found)
	if best == nil {
		return ""
	}
	path := pathOf(best.InstanceLocation, instance)
	constraint := keyword(best)
	detail := strings.Join(strings.Fields(best.ErrorKind.LocalizedString(printer())), " ")
	if utf8.RuneCountInString(detail) > mostDetail {
		detail = string([]rune(detail)[:mostDetail-3]) + "..."
	}
	return refusal(fmt.Sprintf("tool_call to '%s' failed argument validation at %s (%s): %s. The tool was NOT invoked.", name, path, constraint,
		detail), path, constraint, parameters)
}

// handled reports whether e is an upper limit the built-in handler applies itself: a maximum, exclusive maximum, or a maxItems that
// differs from minItems, whose value the tool's own registered parameters state at the same schema location.
func handled(e *jsonschema.ValidationError, local any, own map[string]any) bool {
	var limit *big.Rat
	switch k := e.ErrorKind.(type) {
	case *kind.Maximum:
		limit = k.Want
	case *kind.ExclusiveMaximum:
		limit = k.Want
	case *kind.MaxItems:
		node, _ := at(local, e.SchemaURL).(map[string]any)
		least, leastOK := ratOf(node["minItems"])
		most, mostOK := ratOf(node["maxItems"])
		if leastOK && mostOK && least.Cmp(most) == 0 {
			return false
		}
		limit = new(big.Rat).SetInt64(int64(k.Want))
	default:
		return false
	}
	path := e.ErrorKind.KeywordPath()
	node, _ := at(own, e.SchemaURL).(map[string]any)
	if len(path) == 0 || node == nil {
		return false
	}
	stated, ok := ratOf(node[path[0]])
	return ok && limit != nil && stated.Cmp(limit) == 0
}

// at returns the schema node a compiled schema location names, following the JSON pointer after its '#', or nil when absent.
func at(schema any, location string) any {
	_, fragment, _ := strings.Cut(location, "#")
	if unescaped, err := url.PathUnescape(fragment); err == nil {
		fragment = unescaped
	}
	node := schema
	if fragment == "" {
		return node
	}
	for _, token := range strings.Split(strings.TrimPrefix(fragment, "/"), "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch value := node.(type) {
		case map[string]any:
			next, ok := value[token]
			if !ok {
				return nil
			}
			node = next
		case []any:
			i, err := strconv.Atoi(token)
			if err != nil || i < 0 || i >= len(value) {
				return nil
			}
			node = value[i]
		default:
			return nil
		}
	}
	return node
}

// ratOf converts a JSON schema number into an exact rational.
func ratOf(value any) (*big.Rat, bool) {
	switch n := value.(type) {
	case int:
		return new(big.Rat).SetInt64(int64(n)), true
	case int64:
		return new(big.Rat).SetInt64(n), true
	case float64:
		r := new(big.Rat)
		if r.SetFloat64(n) == nil {
			return nil, false
		}
		return r, true
	case json.Number:
		return new(big.Rat).SetString(n.String())
	}
	return nil, false
}

// names extracts a string slice from either []string or []any.
func names(value any) []string {
	switch list := value.(type) {
	case []string:
		return list
	case []any:
		var out []string
		for _, item := range list {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

// refusal formats a validation failure as a JSON object for the model.
func refusal(text, path, constraint string, parameters map[string]any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(struct {
		Error      string         `json:"error"`
		Path       string         `json:"path"`
		Constraint string         `json:"constraint"`
		Parameters map[string]any `json:"parameters"`
		Hint       string         `json:"hint"`
	}{text, path, constraint, parameters, "Retry tool_call with 'arguments' matching the parameters schema above."})
	if err != nil {
		data, _ := json.Marshal(map[string]string{"error": text})
		return string(data)
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// forLocal normalizes an OpenAPI-style schema for local JSON Schema validation, converting nullable to type/anyOf and stripping format.
func forLocal(node any) any {
	switch value := node.(type) {
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = forLocal(item)
		}
		return out
	case []string:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = item
		}
		return out
	case map[string]any:
		normalized := map[string]any{}
		for key, item := range value {
			_, text := item.(string)
			switch {
			case key == "nullable":
			case key == "format" && text:
			case literal(key):
				normalized[key] = item
			default:
				normalized[key] = forLocal(item)
			}
		}
		if nullable, _ := value["nullable"].(bool); !nullable {
			return normalized
		}
		var types []any
		switch kinds := normalized["type"].(type) {
		case string:
			types = []any{kinds}
		case []any:
			types = kinds
		}
		if types != nil {
			if !slices.Contains(types, any("null")) {
				normalized["type"] = append(slices.Clone(types), "null")
			}
			return normalized
		}
		return map[string]any{"anyOf": []any{normalized, map[string]any{"type": "null"}}}
	}
	return node
}

// outside reports whether node contains a non-local $ref outside literal keywords.
func outside(node any) bool {
	switch value := node.(type) {
	case []any:
		return slices.ContainsFunc(value, outside)
	case map[string]any:
		if ref, ok := value["$ref"].(string); ok && !strings.HasPrefix(ref, "#") {
			return true
		}
		for key, item := range value {
			if !literal(key) && outside(item) {
				return true
			}
		}
	}
	return false
}

// unfetched blocks external schema resolution during compilation.
type unfetched struct{}

func (unfetched) Load(address string) (any, error) {
	return nil, errors.New(address + " is not fetched")
}

// compile compiles a JSON Schema without allowing external references.
func compile(schema any) (*jsonschema.Schema, error) {
	data, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(unfetched{})
	if err := c.AddResource("parameters.json", doc); err != nil {
		return nil, err
	}
	return c.Compile("parameters.json")
}

// instanceOf marshals and unmarshals args so the validator sees exact JSON types and numbers.
func instanceOf(args map[string]any) (any, error) {
	if args == nil {
		args = map[string]any{}
	}
	data, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return jsonschema.UnmarshalJSON(bytes.NewReader(data))
}

// branching reports whether e is an anyOf or oneOf validation error.
func branching(e *jsonschema.ValidationError) bool {
	switch e.ErrorKind.(type) {
	case *kind.AnyOf, *kind.OneOf:
		return true
	}
	return false
}

// flatten expands a ValidationError tree into leaf or branching errors.
func flatten(e *jsonschema.ValidationError) []*jsonschema.ValidationError {
	if branching(e) || len(e.Causes) == 0 {
		return []*jsonschema.ValidationError{e}
	}
	var out []*jsonschema.ValidationError
	for _, cause := range e.Causes {
		out = append(out, flatten(cause)...)
	}
	return out
}

// relevance ranks errors for bestMatch: shallower paths and non-branching keywords rank higher.
func relevance(e *jsonschema.ValidationError) [2]int {
	strong := 1
	if branching(e) {
		strong = 0
	}
	return [2]int{-len(e.InstanceLocation), strong}
}

func compare(a, b [2]int) int {
	if a[0] != b[0] {
		return a[0] - b[0]
	}
	return a[1] - b[1]
}

// bestMatch selects the most helpful validation error to report, porting Python jsonschema's best_match heuristic.
// Across top-level errors, relevance prefers shallower errors and plain keywords over anyOf/oneOf.
// Inside an anyOf or oneOf, only one branch needs to match, so it descends into the deepest branch error
// (the branch the input matched furthest) and stops at the anyOf/oneOf itself if the top two branches tie.
func bestMatch(errs []*jsonschema.ValidationError) *jsonschema.ValidationError {
	if len(errs) == 0 {
		return nil
	}
	best := errs[0]
	for _, e := range errs[1:] {
		if compare(relevance(e), relevance(best)) > 0 {
			best = e
		}
	}
	for branching(best) && len(best.Causes) > 0 {
		var context []*jsonschema.ValidationError
		for _, cause := range best.Causes {
			context = append(context, flatten(cause)...)
		}
		slices.SortStableFunc(context, func(a, b *jsonschema.ValidationError) int { return compare(relevance(a), relevance(b)) })
		if len(context) >= 2 && compare(relevance(context[0]), relevance(context[1])) == 0 {
			return best
		}
		best = context[0]
	}
	return best
}

// keyword returns the violated JSON Schema keyword, or "schema" if none applies.
func keyword(e *jsonschema.ValidationError) string {
	if path := e.ErrorKind.KeywordPath(); len(path) > 0 {
		return path[0]
	}
	switch e.ErrorKind.(type) {
	case *kind.Not:
		return "not"
	case *kind.FalseSchema:
		return "false"
	}
	return "schema"
}

// pathOf formats an instance location path starting with "arguments".
func pathOf(location []string, instance any) string {
	var b strings.Builder
	b.WriteString("arguments")
	at := instance
	plain := identifier()
	for _, token := range location {
		if list, ok := at.([]any); ok {
			if i, err := strconv.Atoi(token); err == nil && i >= 0 && i < len(list) {
				b.WriteByte('[')
				b.WriteString(token)
				b.WriteByte(']')
				at = list[i]
				continue
			}
		}
		if object, ok := at.(map[string]any); ok {
			at = object[token]
		} else {
			at = nil
		}
		if plain.MatchString(token) {
			b.WriteByte('.')
			b.WriteString(token)
		} else {
			quoted, _ := json.Marshal(token)
			b.WriteByte('[')
			b.Write(quoted)
			b.WriteByte(']')
		}
	}
	return b.String()
}
