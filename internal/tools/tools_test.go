package tools

import (
	"encoding/json"
	"reflect"
	"testing"
)

// A tool that requires no argument is sent an empty list of them, which every provider takes, never null, one of no properties an object
// of none, and the arguments a tool requires as it names them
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
			t.Errorf("%s: the schema is sent as %s", c.name, raw)
		}
	}
}

// What the model is sent of each tool, of the schema it holds or of one it builds for the session, holds no null where a schema needs a
// list or an object, a schema that needs nothing is sent as the very map the tool holds, and the tool's own schema, which every session
// shares, is left as it was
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
		t.Errorf("the tools are sent as %s", raw)
	}
	if !reflect.DeepEqual(held, broken()) {
		t.Errorf("the tool's own schema was changed to %v", held)
	}
	function, _ := sent[1]["function"].(map[string]any)
	if reflect.ValueOf(function["parameters"]).Pointer() != reflect.ValueOf(valid["parameters"]).Pointer() {
		t.Error("a schema that needed nothing was sent as a copy")
	}
}
