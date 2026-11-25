package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Messages of the validator in English, for a violation said in its own words
var printer = message.NewPrinter(language.English)

// Name of a property a path says after a dot, any other in brackets
var bare = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Why a value does not fit a schema, in words a person reads, such as "steps is 80, more than the most, 50"; empty when it fits. A schema
// that does not compile fits nothing, which Check says on its own
func Misfit(schema map[string]any, value any) string {
	compiledSchema, err := compile(schema)
	if err != nil {
		return "the schema it is checked against can't be read: " + err.Error()
	}
	data, err := json.Marshal(value)
	if err != nil {
		return "it is no JSON value: " + err.Error()
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return "it is no JSON value: " + err.Error()
	}
	var failed *jsonschema.ValidationError
	if !errors.As(compiledSchema.Validate(instance), &failed) {
		return ""
	}
	return said(first(failed))
}

// The schema compiled as Check compiles it, nothing loaded from elsewhere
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

// The violation said of a failure: the first that broke a keyword of its own, deepest in the value first, a branch of anyOf or oneOf said
// as one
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

// Where in the value a violation is: it for the whole, else the names and places that lead there, such as items[2].name
func where(location []string) string {
	if len(location) == 0 {
		return "it"
	}
	var b strings.Builder
	for i, token := range location {
		switch {
		case isIndex(token):
			b.WriteString("[" + token + "]")
		case bare.MatchString(token) && i == 0:
			b.WriteString(token)
		case bare.MatchString(token):
			b.WriteString("." + token)
		default:
			quoted, _ := json.Marshal(token)
			b.WriteString("[" + string(quoted) + "]")
		}
	}
	return b.String()
}

func isIndex(token string) bool {
	_, err := strconv.Atoi(token)
	return err == nil && !strings.HasPrefix(token, "+") && !strings.HasPrefix(token, "-")
}

// A value as a person reads it in a sentence
func shown(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(data)
}

// A number of a bound as a person reads it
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

// Values joined as a person lists them, quoted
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

// One violation in words
func said(e *jsonschema.ValidationError) string {
	at := where(e.InstanceLocation)
	switch k := e.ErrorKind.(type) {
	case *kind.Type:
		return fmt.Sprintf("%s is %s where %s is wanted", at, k.Got, strings.Join(k.Want, " or "))
	case *kind.Required:
		return fmt.Sprintf("%s lacks %s", at, quotedList(k.Missing))
	case *kind.AdditionalProperties:
		return fmt.Sprintf("%s has %s, which it may not have", at, quotedList(k.Properties))
	case *kind.Enum:
		wanted := make([]string, len(k.Want))
		for i, want := range k.Want {
			wanted[i] = shown(want)
		}
		return fmt.Sprintf("%s is %s, none of %s", at, shown(k.Got), strings.Join(wanted, ", "))
	case *kind.Const:
		return fmt.Sprintf("%s is %s where %s is wanted", at, shown(k.Got), shown(k.Want))
	case *kind.Minimum:
		return fmt.Sprintf("%s is %s, less than the least, %s", at, number(k.Got), number(k.Want))
	case *kind.Maximum:
		return fmt.Sprintf("%s is %s, more than the most, %s", at, number(k.Got), number(k.Want))
	case *kind.ExclusiveMinimum:
		return fmt.Sprintf("%s is %s, which must be more than %s", at, number(k.Got), number(k.Want))
	case *kind.ExclusiveMaximum:
		return fmt.Sprintf("%s is %s, which must be less than %s", at, number(k.Got), number(k.Want))
	case *kind.MultipleOf:
		return fmt.Sprintf("%s is %s, which must be a multiple of %s", at, number(k.Got), number(k.Want))
	case *kind.MinLength:
		return fmt.Sprintf("%s is %d characters long, fewer than the least, %d", at, k.Got, k.Want)
	case *kind.MaxLength:
		return fmt.Sprintf("%s is %d characters long, more than the most, %d", at, k.Got, k.Want)
	case *kind.MinItems:
		return fmt.Sprintf("%s holds %d items, fewer than the least, %d", at, k.Got, k.Want)
	case *kind.MaxItems:
		return fmt.Sprintf("%s holds %d items, more than the most, %d", at, k.Got, k.Want)
	case *kind.MinProperties:
		return fmt.Sprintf("%s has %d properties, fewer than the least, %d", at, k.Got, k.Want)
	case *kind.MaxProperties:
		return fmt.Sprintf("%s has %d properties, more than the most, %d", at, k.Got, k.Want)
	case *kind.Pattern:
		return fmt.Sprintf("%s is %s, which does not match the pattern %s", at, strconv.Quote(k.Got), k.Want)
	case *kind.Format:
		return fmt.Sprintf("%s is %s, which is no %s", at, shown(k.Got), k.Want)
	case *kind.UniqueItems:
		return fmt.Sprintf("%s holds the same item at %d and at %d", at, k.Duplicates[0], k.Duplicates[1])
	case *kind.AnyOf, *kind.OneOf:
		return fmt.Sprintf("%s fits none of the shapes it may take", at)
	case *kind.FalseSchema:
		return fmt.Sprintf("%s may not be there at all", at)
	}
	return at + ": " + e.ErrorKind.LocalizedString(printer)
}
