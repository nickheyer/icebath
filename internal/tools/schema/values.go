package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// English localizer for jsonschema fallback error messages.
var printer = sync.OnceValue(func() *message.Printer { return message.NewPrinter(language.English) })

// Matches bare identifier property names formatted with dot notation.
var bare = lazyRegexp(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Misfit validates value against schema and returns a human-readable error message, or "" if valid.
func Misfit(schema map[string]any, value any) string {
	compiledSchema, err := compile(schema)
	if err != nil {
		return "invalid schema: " + err.Error()
	}
	data, err := json.Marshal(value)
	if err != nil {
		return "invalid JSON value: " + err.Error()
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return "invalid JSON value: " + err.Error()
	}
	var failed *jsonschema.ValidationError
	if !errors.As(compiledSchema.Validate(instance), &failed) {
		return ""
	}
	return said(first(failed))
}

// compile compiles schema without external reference resolution.
func compile(schema map[string]any) (*jsonschema.Schema, error) {
	data, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if m, ok := doc.(map[string]any); ok {
		delete(m, "$schema")
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(unfetched{})
	if err := c.AddResource("value.json", doc); err != nil {
		return nil, err
	}
	return c.Compile("value.json")
}

// first selects the deepest leaf validation error, stopping at anyOf/oneOf unions.
func first(e *jsonschema.ValidationError) *jsonschema.ValidationError {
	switch e.ErrorKind.(type) {
	case *kind.AnyOf, *kind.OneOf:
		return e
	}
	best := e
	for _, cause := range e.Causes {
		if found := first(cause); len(found.InstanceLocation) > len(best.InstanceLocation) || best == e {
			best = found
		}
	}
	return best
}

// where formats an instance JSON pointer path (for example, "items[2].name").
func where(location []string) string {
	if len(location) == 0 {
		return "it"
	}
	var b strings.Builder
	barePattern := bare()
	for i, token := range location {
		switch {
		case isIndex(token):
			b.WriteByte('[')
			b.WriteString(token)
			b.WriteByte(']')
		case barePattern.MatchString(token) && i == 0:
			b.WriteString(token)
		case barePattern.MatchString(token):
			b.WriteByte('.')
			b.WriteString(token)
		default:
			quoted, _ := json.Marshal(token)
			b.WriteByte('[')
			b.Write(quoted)
			b.WriteByte(']')
		}
	}
	return b.String()
}

func isIndex(token string) bool {
	_, err := strconv.Atoi(token)
	return err == nil && !strings.HasPrefix(token, "+") && !strings.HasPrefix(token, "-")
}

// shown formats a value as JSON for error messages.
func shown(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(data)
}

// number formats a rational bound for error messages.
func number(r *big.Rat) string {
	if r == nil {
		return "nothing"
	}
	if r.IsInt() {
		return r.Num().String()
	}
	f, _ := r.Float64()
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// quotedList formats a quoted, comma-separated list joined with "and".
func quotedList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = strconv.Quote(value)
	}
	if len(quoted) < 2 {
		return strings.Join(quoted, "")
	}
	return strings.Join(quoted[:len(quoted)-1], ", ") + " and " + quoted[len(quoted)-1]
}

// said formats a single validation error as a readable message.
func said(e *jsonschema.ValidationError) string {
	at := where(e.InstanceLocation)
	switch k := e.ErrorKind.(type) {
	case *kind.Type:
		return fmt.Sprintf("%s is %s, expected %s", at, k.Got, strings.Join(k.Want, " or "))
	case *kind.Required:
		return fmt.Sprintf("%s is missing %s", at, quotedList(k.Missing))
	case *kind.AdditionalProperties:
		return fmt.Sprintf("%s has %s, which is not allowed", at, quotedList(k.Properties))
	case *kind.Enum:
		wanted := make([]string, len(k.Want))
		for i, want := range k.Want {
			wanted[i] = shown(want)
		}
		return fmt.Sprintf("%s is %s, expected one of %s", at, shown(k.Got), strings.Join(wanted, ", "))
	case *kind.Const:
		return fmt.Sprintf("%s is %s, expected %s", at, shown(k.Got), shown(k.Want))
	case *kind.Minimum:
		return fmt.Sprintf("%s is %s, below the minimum of %s", at, number(k.Got), number(k.Want))
	case *kind.Maximum:
		return fmt.Sprintf("%s is %s, above the maximum of %s", at, number(k.Got), number(k.Want))
	case *kind.ExclusiveMinimum:
		return fmt.Sprintf("%s is %s, which must be more than %s", at, number(k.Got), number(k.Want))
	case *kind.ExclusiveMaximum:
		return fmt.Sprintf("%s is %s, which must be less than %s", at, number(k.Got), number(k.Want))
	case *kind.MultipleOf:
		return fmt.Sprintf("%s is %s, which must be a multiple of %s", at, number(k.Got), number(k.Want))
	case *kind.MinLength:
		return fmt.Sprintf("%s is %d characters long, below the minimum of %d", at, k.Got, k.Want)
	case *kind.MaxLength:
		return fmt.Sprintf("%s is %d characters long, above the maximum of %d", at, k.Got, k.Want)
	case *kind.MinItems:
		return fmt.Sprintf("%s has %d items, below the minimum of %d", at, k.Got, k.Want)
	case *kind.MaxItems:
		return fmt.Sprintf("%s has %d items, above the maximum of %d", at, k.Got, k.Want)
	case *kind.MinProperties:
		return fmt.Sprintf("%s has %d properties, below the minimum of %d", at, k.Got, k.Want)
	case *kind.MaxProperties:
		return fmt.Sprintf("%s has %d properties, above the maximum of %d", at, k.Got, k.Want)
	case *kind.Pattern:
		return fmt.Sprintf("%s is %s, which does not match the pattern %s", at, strconv.Quote(k.Got), k.Want)
	case *kind.Format:
		return fmt.Sprintf("%s is %s, which is not a valid %s", at, shown(k.Got), k.Want)
	case *kind.UniqueItems:
		return fmt.Sprintf("%s has the same item at %d and at %d", at, k.Duplicates[0], k.Duplicates[1])
	case *kind.AnyOf, *kind.OneOf:
		return fmt.Sprintf("%s does not match any allowed schema", at)
	case *kind.FalseSchema:
		return fmt.Sprintf("%s is not allowed", at)
	}
	return at + ": " + e.ErrorKind.LocalizedString(printer())
}
