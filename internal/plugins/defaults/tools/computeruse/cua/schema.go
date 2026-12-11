package cua

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// unfetched refuses every schema reference outside the tool schema.
type unfetched struct{}

func (unfetched) Load(address string) (any, error) {
	return nil, errors.New(address + " is not fetched")
}

// valueFits validates value against property's schema inside a tool input schema. References resolve against the whole tool schema,
// which is itself checked against its meta-schema first. A schema naming a dialect this validator does not know is read as the latest
// dialect.
func valueFits(schema map[string]any, property string, value any) (bool, error) {
	compiled, err := compileProperty(schema, property, true)
	if err != nil {
		return false, err
	}
	instance, err := decoded(value)
	if err != nil {
		return false, err
	}
	return compiled.Validate(instance) == nil, nil
}

// compileProperty compiles the subschema at /properties/<property>, retrying without $schema when the declared dialect is unknown. A
// schema that fails its own known dialect's meta-schema is invalid and stays an error.
func compileProperty(schema map[string]any, property string, dialect bool) (*jsonschema.Schema, error) {
	doc, err := decoded(schema)
	if err != nil {
		return nil, err
	}
	root, _ := doc.(map[string]any)
	if root == nil {
		return nil, errors.New("tool input schema is not an object")
	}
	declared, _ := root["$schema"].(string)
	if !dialect {
		delete(root, "$schema")
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(unfetched{})
	if err := c.AddResource("tool.json", root); err != nil {
		return nil, err
	}
	if _, err := c.Compile("tool.json"); err != nil {
		if dialect && declared != "" && unknownDialect(err, declared) {
			return compileProperty(schema, property, false)
		}
		return nil, err
	}
	pointer := strings.NewReplacer("~", "~0", "/", "~1").Replace(property)
	return c.Compile("tool.json#/properties/" + url.PathEscape(pointer))
}

// unknownDialect reports whether err comes from a $schema this validator does not know: an unsupported draft, an unparseable
// meta-schema address, or the refused fetch of the declared meta-schema.
func unknownDialect(err error, declared string) bool {
	if _, ok := errors.AsType[*jsonschema.UnsupportedDraftError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*jsonschema.InvalidMetaSchemaURLError](err); ok {
		return true
	}
	load, ok := errors.AsType[*jsonschema.LoadURLError](err)
	trim := func(address string) string { return strings.TrimRight(strings.SplitN(address, "#", 2)[0], "/") }
	return ok && trim(load.URL) == trim(declared)
}

// decoded round-trips v through JSON so the validator sees exact JSON types and numbers.
func decoded(v any) (any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return jsonschema.UnmarshalJSON(bytes.NewReader(data))
}
