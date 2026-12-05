package toolsearch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Keywords whose values are data a schema compares with, never schemas themselves
var literals = map[string]bool{"const": true, "default": true, "enum": true, "example": true, "examples": true}

// Name of an argument a path names after a dot, any other in brackets
var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// mostDetail is the context budget for a violation's detail in the model's error: a longer one is cut and ends with "...".
const mostDetail = 600

// Messages of the validator in English
var printer = message.NewPrinter(language.English)

// Why the arguments a tool_call gives the tool of the name do not fit its parameters, as the model reads it: the required ones it lacks,
// otherwise the violation of the schema python-jsonschema's best_match would pick, with where it is and the parameters to retry with. Empty
// when they fit, and when the schema can't be checked here: one that refers to a schema elsewhere, which is never fetched, or one that
// does not compile, so a call is refused only for what is certainly wrong
func Validate(name string, parameters, args map[string]any) string {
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
	best := bestMatch(flatten(failed))
	if best == nil {
		return ""
	}
	path := pathOf(best.InstanceLocation, instance)
	constraint := keyword(best)
	detail := strings.Join(strings.Fields(best.ErrorKind.LocalizedString(printer)), " ")
	if utf8.RuneCountInString(detail) > mostDetail {
		detail = string([]rune(detail)[:mostDetail-3]) + "..."
	}
	return refusal(fmt.Sprintf("tool_call to '%s' failed argument validation at %s (%s): %s. The tool was NOT invoked.", name, path, constraint,
		detail), path, constraint, parameters)
}

// Names a list of the schema holds, whichever way it was read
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

// The refusal as a JSON object: the error, where it is, the keyword it broke, the parameters and how to retry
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

// Copy of a schema as JSON Schema reads it: OpenAPI's nullable true lets null through, a format, which python-jsonschema never asserts, is
// left out, and the values of literal keywords stay as they are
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
			case literals[key]:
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

// Whether the schema refers to a schema outside itself anywhere but in literal values
func outside(node any) bool {
	switch value := node.(type) {
	case []any:
		return slices.ContainsFunc(value, outside)
	case map[string]any:
		if ref, ok := value["$ref"].(string); ok && !strings.HasPrefix(ref, "#") {
			return true
		}
		for key, item := range value {
			if !literals[key] && outside(item) {
				return true
			}
		}
	}
	return false
}

// Loader that loads nothing, so compiling never reaches outside the schema
type unfetched struct{}

func (unfetched) Load(address string) (any, error) {
	return nil, errors.New(address + " is not fetched")
}

// The schema compiled with nothing loaded from elsewhere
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

// Arguments as the validator reads JSON values, numbers kept exact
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

// Whether the error is of a keyword whose branches failed together, anyOf or oneOf, which python-jsonschema holds as one error with the
// errors of its branches as its context
func branching(e *jsonschema.ValidationError) bool {
	switch e.ErrorKind.(type) {
	case *kind.AnyOf, *kind.OneOf:
		return true
	}
	return false
}

// The violations an error stands for, as python-jsonschema yields them: each one that broke a keyword, an anyOf or a oneOf as one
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

// How relevant a violation is as best_match weighs it: the shallower first, then one of a keyword other than anyOf and oneOf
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

// The violation best_match picks: the most relevant, the first of those that weigh the same, then while it is one of branches the least
// relevant violation of its branches, unless the two least relevant weigh the same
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

// Keyword a violation broke, schema when it names none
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

// Where in the arguments a violation is: arguments, then a name after a dot or in brackets, an index of a list in brackets
func pathOf(location []string, instance any) string {
	var b strings.Builder
	b.WriteString("arguments")
	at := instance
	for _, token := range location {
		if list, ok := at.([]any); ok {
			if i, err := strconv.Atoi(token); err == nil && i >= 0 && i < len(list) {
				b.WriteString("[" + token + "]")
				at = list[i]
				continue
			}
		}
		if object, ok := at.(map[string]any); ok {
			at = object[token]
		} else {
			at = nil
		}
		if identifier.MatchString(token) {
			b.WriteString("." + token)
		} else {
			quoted, _ := json.Marshal(token)
			b.WriteString("[" + string(quoted) + "]")
		}
	}
	return b.String()
}
