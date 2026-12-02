package transport

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
)

// Text of a value as JSON, its keys sorted
func encoded(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Whether two maps are the very same map, not one a copy of the other
func same(a, b map[string]any) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// A schema is sent with no keyword whose value must be a list or an object holding null or a value of another kind, at any depth, each
// property kept with what else it says, the schema given left as it was, and a fitted schema fitted again left as it is
func TestSchemaFitsWhatProvidersTake(t *testing.T) {
	cases := []struct {
		name   string
		schema func() map[string]any
		want   string
	}{
		{"a required of null requires nothing", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": nil}
		}, `{"properties":{"path":{"type":"string"}},"required":[],"type":"object"}`},
		{"a required of a nil list requires nothing", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string(nil)}
		}, `{"properties":{"path":{"type":"string"}},"required":[],"type":"object"}`},
		{"an enum of null goes, the property kept with its type and description", func() map[string]any {
			return map[string]any{"type": "object", "required": []string{}, "properties": map[string]any{
				"step": map[string]any{"type": "string", "description": "Step to run", "enum": nil}}}
		}, `{"properties":{"step":{"description":"Step to run","type":"string"}},"required":[],"type":"object"}`},
		{"an enum of nothing goes", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"step": map[string]any{"type": "string", "enum": []string{}}}}
		}, `{"properties":{"step":{"type":"string"}},"type":"object"}`},
		{"under properties, items and anyOf", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"phases": map[string]any{"type": "array", "items": map[string]any{
				"anyOf": []any{nil, map[string]any{"type": "object", "properties": nil, "required": nil},
					map[string]any{"type": "string", "enum": []any{}}}}}}}
		}, `{"properties":{"phases":{"items":{"anyOf":[{"properties":{},"required":[],"type":"object"},{"type":"string"}]},"type":"array"}},` +
			`"type":"object"}`},
		{"properties of null are none", func() map[string]any {
			return map[string]any{"type": "object", "properties": nil, "required": []string{}}
		}, `{"properties":{},"required":[],"type":"object"}`},
		{"properties as a list are none", func() map[string]any {
			return map[string]any{"type": "object", "properties": []any{}}
		}, `{"properties":{},"type":"object"}`},
		{"items of null take any item", func() map[string]any {
			return map[string]any{"type": "array", "items": nil}
		}, `{"items":{},"type":"array"}`},
		{"items named by a type alone are of that type", func() map[string]any {
			return map[string]any{"type": "array", "items": "string"}
		}, `{"items":{"type":"string"},"type":"array"}`},
		{"a union of null or of nothing goes, and a lone schema is a list of it", func() map[string]any {
			return map[string]any{"anyOf": nil, "oneOf": []any{}, "allOf": map[string]any{"type": "string"}}
		}, `{"allOf":[{"type":"string"}]}`},
		{"a place of null takes anything, the places after it kept", func() map[string]any {
			return map[string]any{"type": "array", "prefixItems": []any{map[string]any{"type": "string"}, nil, map[string]any{"type": "integer"}}}
		}, `{"prefixItems":[{"type":"string"},{},{"type":"integer"}],"type":"array"}`},
		{"a type of null goes, and a list keeps its words once", func() map[string]any {
			return map[string]any{"properties": map[string]any{"a": map[string]any{"type": nil},
				"b": map[string]any{"type": []any{"string", nil, "string", "null"}}}}
		}, `{"properties":{"a":{},"b":{"type":["string","null"]}}}`},
		{"definitions of null go, and a definition of null takes anything", func() map[string]any {
			return map[string]any{"$ref": "#/$defs/a", "definitions": nil, "$defs": map[string]any{"a": nil,
				"b": map[string]any{"type": "object", "required": nil}}}
		}, `{"$defs":{"a":{},"b":{"required":[],"type":"object"}},"$ref":"#/$defs/a"}`},
		{"one schema of null goes", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": nil, "not": nil}
		}, `{"properties":{},"type":"object"}`},
		{"a word of null goes, and data of null stays", func() map[string]any {
			return map[string]any{"type": "string", "description": nil, "title": nil, "pattern": nil, "default": nil, "const": nil}
		}, `{"const":null,"default":null,"type":"string"}`},
		{"examples of null go, and a lone example is a list of it", func() map[string]any {
			return map[string]any{"properties": map[string]any{"a": map[string]any{"examples": nil}, "b": map[string]any{"examples": "x"}}}
		}, `{"properties":{"a":{},"b":{"examples":["x"]}}}`},
		{"a property required by a flag of its own, as the third draft had it, is required by its parent", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string", "required": true},
				"mode": map[string]any{"type": "string", "required": false}}}
		}, `{"properties":{"mode":{"type":"string"},"path":{"type":"string"}},"required":["path"],"type":"object"}`},
		{"required names that are no text or repeat go", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{"a", 3, "a", nil, "b"}}
		}, `{"properties":{},"required":["a","b"],"type":"object"}`},
		{"a property named as a keyword is a property", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"required": map[string]any{"type": "boolean"},
				"enum": map[string]any{"type": "string", "enum": nil}}}
		}, `{"properties":{"enum":{"type":"string"},"required":{"type":"boolean"}},"type":"object"}`},
		{"dependencies of null go, and a lone name is a list of it", func() map[string]any {
			return map[string]any{"dependentRequired": map[string]any{"a": nil, "b": "c", "d": []any{"e", "e"}},
				"dependencies": map[string]any{"x": nil, "y": map[string]any{"required": nil}}}
		}, `{"dependencies":{"y":{"required":[]}},"dependentRequired":{"b":["c"],"d":["e"]}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			given := c.schema()
			fitted := schema.Fit(given)
			if got := encoded(t, fitted); got != c.want {
				t.Errorf("fitted as %s, want %s", got, c.want)
			}
			if !reflect.DeepEqual(given, c.schema()) {
				t.Errorf("the schema given was changed to %s", encoded(t, given))
			}
			if again := schema.Fit(fitted); !same(again, fitted) {
				t.Errorf("a fitted schema was fitted again, to %s", encoded(t, again))
			}
		})
	}
}

// A schema every provider takes already is sent as the very map it is, so what the model reads of a tool never changes
func TestSchemaLeavesValidOnesAsTheyAre(t *testing.T) {
	valid := map[string]any{"type": "object", "description": "Runs the steps", "required": []string{"path"}, "additionalProperties": false,
		"properties": map[string]any{
			"path":   map[string]any{"type": "string", "description": "Folder", "default": nil},
			"phases": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "string", "enum": []string{"build", "test"}}},
			"limit":  map[string]any{"type": []any{"integer", "null"}, "enum": []int{1, 2, 3}},
			"mode":   map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "null"}}, "examples": []any{"a"}},
			"tuple":  map[string]any{"type": "array", "prefixItems": []any{map[string]any{"type": "string"}, true}, "items": false},
			"free": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"},
				"patternProperties": map[string]any{"^x-": true}},
			"ref":  map[string]any{"$ref": "#/$defs/Item"},
			"data": map[string]any{"const": nil, "x-note": nil},
		},
		"$defs":             map[string]any{"Item": map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}}},
		"dependentRequired": map[string]any{"path": []string{"phases"}},
	}
	before := encoded(t, valid)
	if fitted := schema.Fit(valid); !same(fitted, valid) {
		t.Errorf("a valid schema was sent as %s", encoded(t, fitted))
	}
	if after := encoded(t, valid); after != before {
		t.Errorf("a valid schema was changed to %s", after)
	}
}

// Wire of the test's own: every client it makes keeps the last request it was sent
type recorder struct {
	heard *provider.Request
}

func (r *recorder) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return &recording{recorder: r, route: route}, nil
	}}
}

// Client the recorder made
type recording struct {
	recorder *recorder
	route    provider.Route
}

func (c *recording) Route() provider.Route { return c.route }

func (c *recording) Stream(_ context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	c.recorder.heard = request
	return &provider.Response{FinishReason: "stop"}, nil
}

// The tools of a request and the schema its reply must follow reach the wire fitted, the request the agent built left as it was, a tool
// that needs nothing sent as the very map it is, and a request that needs nothing sent as it is
func TestRequestsReachTheWireFitted(t *testing.T) {
	broken := func() *provider.Request {
		return &provider.Request{Model: "m", Tools: []map[string]any{
			{"type": "function", "function": map[string]any{"name": "verify_project", "description": "Verify a project", "parameters": map[string]any{
				"type": "object", "required": []string(nil), "properties": map[string]any{"phases": map[string]any{"type": "array",
					"items": map[string]any{"type": "string", "enum": []string{"build", "test"}}}}}}},
			{"type": "function", "function": map[string]any{"name": "read_file", "description": nil, "parameters": map[string]any{
				"type": "object", "required": []string{"path"}, "properties": map[string]any{"path": map[string]any{"type": "string"}}}}},
			{"type": "function", "function": map[string]any{"name": "list", "parameters": nil}},
			{"type": "function", "function": map[string]any{"name": "ping"}},
		}, Format: &provider.Format{Name: "title", Schema: map[string]any{"type": "object",
			"properties": map[string]any{"title": map[string]any{"type": "string"}}, "required": nil}}}
	}
	wire := &recorder{}
	registry := &Registry{}
	registry.Register(wire)
	client, err := registry.Client(provider.Route{Provider: "acme", Mode: provider.ModeChatCompletions, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	request := broken()
	if _, err := client.Stream(context.Background(), request, nil); err != nil {
		t.Fatal(err)
	}
	heard := wire.heard
	want := `[{"function":{"description":"Verify a project","name":"verify_project","parameters":{"properties":{"phases":{"items":` +
		`{"enum":["build","test"],"type":"string"},"type":"array"}},"required":[],"type":"object"}},"type":"function"},` +
		`{"function":{"name":"read_file","parameters":{"properties":{"path":{"type":"string"}},"required":["path"],"type":"object"}},` +
		`"type":"function"},{"function":{"name":"list","parameters":{"properties":{},"type":"object"}},"type":"function"},` +
		`{"function":{"name":"ping"},"type":"function"}]`
	if got := encoded(t, heard.Tools); got != want {
		t.Errorf("the tools reached the wire as %s", got)
	}
	if got := encoded(t, heard.Format.Schema); got != `{"properties":{"title":{"type":"string"}},"required":[],"type":"object"}` {
		t.Errorf("the schema of the reply reached the wire as %s", got)
	}
	if !reflect.DeepEqual(request, broken()) {
		t.Error("the request the agent built was changed")
	}
	if !same(heard.Tools[3], request.Tools[3]) {
		t.Error("a tool that needed nothing reached the wire as a copy")
	}

	// A request that needs nothing reaches the wire as it is
	valid := &provider.Request{Model: "m", Tools: []map[string]any{{"type": "function", "function": map[string]any{"name": "ping",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}},
		Format: &provider.Format{Name: "title", Schema: map[string]any{"type": "object"}}}
	if _, err := client.Stream(context.Background(), valid, nil); err != nil {
		t.Fatal(err)
	}
	if wire.heard != valid {
		t.Error("a request that needed nothing reached the wire as a copy")
	}

	// A reply format of no schema asks for no shape
	shapeless := &provider.Request{Model: "m", Format: &provider.Format{Name: "title"}}
	if _, err := client.Stream(context.Background(), shapeless, nil); err != nil {
		t.Fatal(err)
	}
	if wire.heard.Format != nil || shapeless.Format == nil {
		t.Errorf("a reply format of no schema reached the wire as %+v, the request keeping %+v", wire.heard.Format, shapeless.Format)
	}
}
