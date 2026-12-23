package transport

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
)

// encoded marshals value to deterministic JSON for test assertions.
func encoded(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// same reports whether a and b reference the exact same map pointer.
func same(a, b map[string]any) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// schema.Fit normalizes null and mismatched keyword values across nested schemas without mutating input
// and is idempotent on already-fitted schemas.
func TestSchemaFitsWhatProvidersTake(t *testing.T) {
	cases := []struct {
		name   string
		schema func() map[string]any
		want   string
	}{
		{"null required becomes empty array", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": nil}
		}, `{"properties":{"path":{"type":"string"}},"required":[],"type":"object"}`},
		{"typed nil required becomes empty array", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string(nil)}
		}, `{"properties":{"path":{"type":"string"}},"required":[],"type":"object"}`},
		{"null enum is stripped while keeping type and description", func() map[string]any {
			return map[string]any{"type": "object", "required": []string{}, "properties": map[string]any{
				"step": map[string]any{"type": "string", "description": "Step to run", "enum": nil}}}
		}, `{"properties":{"step":{"description":"Step to run","type":"string"}},"required":[],"type":"object"}`},
		{"empty enum is stripped", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"step": map[string]any{"type": "string", "enum": []string{}}}}
		}, `{"properties":{"step":{"type":"string"}},"type":"object"}`},
		{"nested under properties, items, and anyOf", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"phases": map[string]any{"type": "array", "items": map[string]any{
				"anyOf": []any{nil, map[string]any{"type": "object", "properties": nil, "required": nil},
					map[string]any{"type": "string", "enum": []any{}}}}}}}
		}, `{"properties":{"phases":{"items":{"anyOf":[{"properties":{},"required":[],"type":"object"},{"type":"string"}]},"type":"array"}},` +
			`"type":"object"}`},
		{"null properties becomes empty object", func() map[string]any {
			return map[string]any{"type": "object", "properties": nil, "required": []string{}}
		}, `{"properties":{},"required":[],"type":"object"}`},
		{"slice properties becomes empty object", func() map[string]any {
			return map[string]any{"type": "object", "properties": []any{}}
		}, `{"properties":{},"type":"object"}`},
		{"null items becomes empty schema", func() map[string]any {
			return map[string]any{"type": "array", "items": nil}
		}, `{"items":{},"type":"array"}`},
		{"string items becomes typed schema", func() map[string]any {
			return map[string]any{"type": "array", "items": "string"}
		}, `{"items":{"type":"string"},"type":"array"}`},
		{"null/empty unions stripped and single-object allOf wrapped", func() map[string]any {
			return map[string]any{"anyOf": nil, "oneOf": []any{}, "allOf": map[string]any{"type": "string"}}
		}, `{"allOf":[{"type":"string"}]}`},
		{"null prefixItems entry becomes empty schema", func() map[string]any {
			return map[string]any{"type": "array", "prefixItems": []any{map[string]any{"type": "string"}, nil, map[string]any{"type": "integer"}}}
		}, `{"prefixItems":[{"type":"string"},{},{"type":"integer"}],"type":"array"}`},
		{"null type stripped and type list deduplicated", func() map[string]any {
			return map[string]any{"properties": map[string]any{"a": map[string]any{"type": nil},
				"b": map[string]any{"type": []any{"string", nil, "string", "null"}}}}
		}, `{"properties":{"a":{},"b":{"type":["string","null"]}}}`},
		{"null definitions stripped and null $defs entry becomes empty schema", func() map[string]any {
			return map[string]any{"$ref": "#/$defs/a", "definitions": nil, "$defs": map[string]any{"a": nil,
				"b": map[string]any{"type": "object", "required": nil}}}
		}, `{"$defs":{"a":{},"b":{"required":[],"type":"object"}},"$ref":"#/$defs/a"}`},
		{"null subschema keywords stripped", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": nil, "not": nil}
		}, `{"properties":{},"type":"object"}`},
		{"null metadata keywords stripped while null const/default stay", func() map[string]any {
			return map[string]any{"type": "string", "description": nil, "title": nil, "pattern": nil, "default": nil, "const": nil}
		}, `{"const":null,"default":null,"type":"string"}`},
		{"null examples stripped and scalar example wrapped", func() map[string]any {
			return map[string]any{"properties": map[string]any{"a": map[string]any{"examples": nil}, "b": map[string]any{"examples": "x"}}}
		}, `{"properties":{"a":{},"b":{"examples":["x"]}}}`},
		{"draft-03 per-property required bool promoted to parent", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string", "required": true},
				"mode": map[string]any{"type": "string", "required": false}}}
		}, `{"properties":{"mode":{"type":"string"},"path":{"type":"string"}},"required":["path"],"type":"object"}`},
		{"non-string and duplicate required entries stripped", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{"a", 3, "a", nil, "b"}}
		}, `{"properties":{},"required":["a","b"],"type":"object"}`},
		{"properties named like schema keywords preserved", func() map[string]any {
			return map[string]any{"type": "object", "properties": map[string]any{"required": map[string]any{"type": "boolean"},
				"enum": map[string]any{"type": "string", "enum": nil}}}
		}, `{"properties":{"enum":{"type":"string"},"required":{"type":"boolean"}},"type":"object"}`},
		{"null dependencies stripped and scalar dependency wrapped", func() map[string]any {
			return map[string]any{"dependentRequired": map[string]any{"a": nil, "b": "c", "d": []any{"e", "e"}},
				"dependencies": map[string]any{"x": nil, "y": map[string]any{"required": nil}}}
		}, `{"dependencies":{"y":{"required":[]}},"dependentRequired":{"b":["c"],"d":["e"]}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			given := c.schema()
			fitted := schema.Fit(given)
			if got := encoded(t, fitted); got != c.want {
				t.Errorf("Fit = %s, want %s", got, c.want)
			}
			if !reflect.DeepEqual(given, c.schema()) {
				t.Errorf("input schema was mutated to %s", encoded(t, given))
			}
			if again := schema.Fit(fitted); !same(again, fitted) {
				t.Errorf("re-fitting produced a new map: %s", encoded(t, again))
			}
		})
	}
}

// Already-valid schemas are returned unmodified with identical map pointers.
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
		t.Errorf("valid schema was copied to %s", encoded(t, fitted))
	}
	if after := encoded(t, valid); after != before {
		t.Errorf("valid schema was mutated to %s", after)
	}
}

// recorder is a test Registrant storing the last request received by Stream.
type recorder struct {
	heard *provider.Request
}

func (r *recorder) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return &recording{recorder: r, route: route}, nil
	}}
}

// recording implements provider.Client for recorder.
type recording struct {
	recorder *recorder
	route    provider.Route
}

func (c *recording) Route() provider.Route { return c.route }

func (c *recording) Stream(_ context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	c.recorder.heard = request
	return &provider.Response{FinishReason: "stop"}, nil
}

// Tool and response schemas are fitted before reaching the wire without mutating the original request,
// while already-valid tools and requests pass through without copying.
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
		t.Errorf("tools reached wire as %s", got)
	}
	if got := encoded(t, heard.Format.Schema); got != `{"properties":{"title":{"type":"string"}},"required":[],"type":"object"}` {
		t.Errorf("response format schema reached wire as %s", got)
	}
	if !reflect.DeepEqual(request, broken()) {
		t.Error("input request was mutated")
	}
	if !same(heard.Tools[3], request.Tools[3]) {
		t.Error("valid tool was unnecessarily copied")
	}

	// Already-valid requests pass through without copying.
	valid := &provider.Request{Model: "m", Tools: []map[string]any{{"type": "function", "function": map[string]any{"name": "ping",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}},
		Format: &provider.Format{Name: "title", Schema: map[string]any{"type": "object"}}}
	if _, err := client.Stream(context.Background(), valid, nil); err != nil {
		t.Fatal(err)
	}
	if wire.heard != valid {
		t.Error("valid request was unnecessarily copied")
	}

	// Format with a nil schema clears Format before sending.
	shapeless := &provider.Request{Model: "m", Format: &provider.Format{Name: "title"}}
	if _, err := client.Stream(context.Background(), shapeless, nil); err != nil {
		t.Fatal(err)
	}
	if wire.heard.Format != nil || shapeless.Format == nil {
		t.Errorf("nil-schema Format reached wire as %+v, input kept %+v", wire.heard.Format, shapeless.Format)
	}
}

// Broken tool call arguments are repaired: trailing commas dropped, unclosed objects and arrays closed in order, surplus closing
// braces trimmed, and empty or Python-None arguments replaced with an empty object.
func TestBrokenToolArgumentsAreRepaired(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		`{"a": 1,}`:     `{"a": 1}`,
		`{"a": [1, 2`:   `{"a": [1, 2]}`,
		`{"a": 1}}`:     `{"a": 1}`,
		"  ":            "{}",
		"None":          "{}",
		`{"a": [1, 2]}`: `{"a":[1,2]}`,
	} {
		if got := repair(raw, "search", false); got != want {
			t.Errorf("repair(%q) = %q, want %q", raw, got, want)
		}
	}
}
