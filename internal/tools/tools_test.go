package tools

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestSchemaRequiresNothingAsAnEmptyList verifies Schema encodes nil required slices as [] and nil properties as {}.
func TestSchemaRequiresNothingAsAnEmptyList(t *testing.T) {
	path := map[string]any{"path": Property("string", "Folder")}
	cases := []struct {
		name       string
		required   []string
		properties map[string]any
		want       string
	}{
		{"none required", nil, path,
			`{"description":"Lists a folder","parameters":{"properties":{"path":{"description":"Folder","type":"string"}},"required":[],"type":"object"}}`},
		{"none required and no properties", nil, nil, `{"description":"Lists a folder","parameters":{"properties":{},"required":[],"type":"object"}}`},
		{"one required", []string{"path"}, path,
			`{"description":"Lists a folder","parameters":{"properties":{"path":{"description":"Folder","type":"string"}},"required":["path"],` +
				`"type":"object"}}`},
	}
	for _, c := range cases {
		raw, err := json.Marshal(Schema("Lists a folder", c.required, c.properties))
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != c.want {
			t.Errorf("%s: schema = %s, want %s", c.name, raw, c.want)
		}
	}
}

// TestDefinitionsSendSchemasProvidersTake verifies Definitions sanitizes schemas without mutating the tool's
// shared definition map, and reuses already-valid parameter maps without copying.
func TestDefinitionsSendSchemasProvidersTake(t *testing.T) {
	broken := func() map[string]any {
		return map[string]any{"description": "Runs the steps", "parameters": map[string]any{"type": "object", "required": []string(nil),
			"properties": map[string]any{"phases": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string(nil)}}}}}
	}
	held := broken()
	valid := Schema("Reads a file", []string{"path"}, map[string]any{"path": Property("string", "File to read")})
	picked := Def{Name: "pick", Schema: valid, Dynamic: func(*Env) map[string]any {
		return map[string]any{"description": "Picks one", "parameters": map[string]any{"type": "object", "properties": nil}}
	}}
	sent := Definitions([]Def{{Name: "run_steps", Schema: held}, {Name: "read_file", Schema: valid}, picked}, &Env{})
	raw, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"function":{"description":"Runs the steps","name":"run_steps","parameters":{"properties":{"phases":{"items":{"type":"string"},` +
		`"type":"array"}},"required":[],"type":"object"}},"type":"function"},{"function":{"description":"Reads a file","name":"read_file",` +
		`"parameters":{"properties":{"path":{"description":"File to read","type":"string"}},"required":["path"],"type":"object"}},` +
		`"type":"function"},{"function":{"description":"Picks one","name":"pick","parameters":{"properties":{},"required":[],"type":"object"}},` +
		`"type":"function"}]`
	if string(raw) != want {
		t.Errorf("Definitions() = %s, want %s", raw, want)
	}
	if !reflect.DeepEqual(held, broken()) {
		t.Errorf("tool schema was mutated: %v", held)
	}
	function, _ := sent[1]["function"].(map[string]any)
	if reflect.ValueOf(function["parameters"]).Pointer() != reflect.ValueOf(valid["parameters"]).Pointer() {
		t.Error("already-valid schema parameters were unnecessarily copied")
	}
}
