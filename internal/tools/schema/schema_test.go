package schema

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// The JSON given as a map
func read(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("bad fixture: %v", err)
	}
	return out
}

// The value as JSON reads it back, so maps and lists of any Go type compare as the JSON they are
func back(t *testing.T, value any) any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func empty() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}}
}

// alpha's cases of SanitizeToolSchemas, one by one
func TestSanitizeAsAlpha(t *testing.T) {
	props := func(params map[string]any) map[string]any { return params["properties"].(map[string]any) }
	if got := Sanitize(read(t, `{"type":"object"}`)); !reflect.DeepEqual(back(t, got), back(t, empty())) {
		t.Errorf("an object without properties: %v", got)
	}
	args := props(Sanitize(read(t, `{"type":"object","properties":{"name":{"type":"string"},"arguments":{"type":"object",`+
		`"description":"free-form"}},"required":["name"]}`)))["arguments"].(map[string]any)
	if args["type"] != "object" || len(args["properties"].(map[string]any)) != 0 || args["description"] != "free-form" {
		t.Errorf("a nested object without properties: %v", args)
	}
	payload := props(Sanitize(read(t, `{"type":"object","properties":{"payload":"object"}}`)))["payload"].(map[string]any)
	if payload["type"] != "object" || len(payload["properties"].(map[string]any)) != 0 {
		t.Errorf("a bare type name: %v", payload)
	}
	maybe := props(Sanitize(read(t, `{"type":"object","properties":{"maybe_name":{"type":["string","null"]}}}`)))["maybe_name"].(map[string]any)
	if maybe["type"] != "string" || maybe["nullable"] != true {
		t.Errorf("a nullable type list: %v", maybe)
	}
	status := props(Sanitize(read(t, `{"type":"object","properties":{"status":{"type":["number","string"],"description":"status filter"}}}`)))["status"].(map[string]any)
	if _, has := status["type"]; has || !reflect.DeepEqual(back(t, status["anyOf"]), back(t, []any{map[string]any{"type": "number"},
		map[string]any{"type": "string"}})) || status["nullable"] != nil || status["description"] != "status filter" {
		t.Errorf("a list of types: %v", status)
	}
	if props(Sanitize(read(t, `{"type":"object","properties":{"n":{"type":["null"]}}}`)))["n"].(map[string]any)["type"] != "null" {
		t.Error("a list of null alone")
	}
	if s := props(Sanitize(read(t, `{"type":"object","properties":{"s":{"type":["string"]}}}`)))["s"].(map[string]any); s["type"] != "string" ||
		s["nullable"] != nil {
		t.Errorf("a list of one type: %v", s)
	}
	variants := props(Sanitize(read(t, `{"type":"object","properties":{"opt":{"anyOf":[{"type":"object"},{"type":"string"}]}}}`)))["opt"].(map[string]any)["anyOf"].([]any)
	if !reflect.DeepEqual(back(t, variants[0]), back(t, empty())) || !reflect.DeepEqual(back(t, variants[1]), back(t, map[string]any{"type": "string"})) {
		t.Errorf("the branches of a union: %v", variants)
	}
	if got := Sanitize(nil); !reflect.DeepEqual(back(t, got), back(t, empty())) {
		t.Errorf("no parameters: %v", got)
	}
	if got := Sanitize("object"); !reflect.DeepEqual(back(t, got), back(t, empty())) {
		t.Errorf("parameters of a bare word: %v", got)
	}
	if got := Sanitize(read(t, `{"type":"object","properties":{"name":{"type":"string"}},"required":["name","missing_field"]}`)); !reflect.DeepEqual(
		back(t, got["required"]), []any{"name"}) {
		t.Errorf("required naming what is no property: %v", got["required"])
	}
	for _, text := range []string{`{"type":"object","properties":{},"required":[]}`,
		`{"type":"object","properties":{"name":{"type":"string"}},"required":["missing_field"]}`} {
		if got := Sanitize(read(t, text)); !reflect.DeepEqual(back(t, got["required"]), []any{}) {
			t.Errorf("Sanitize(%s) required = %v, want an empty list", text, got["required"])
		}
	}
	whole := read(t, `{"type":"object","properties":{"path":{"type":"string","description":"File path"},"offset":{"type":"integer","minimum":1}},`+
		`"required":["path"]}`)
	if got := Sanitize(clone(whole)); !reflect.DeepEqual(back(t, got), back(t, whole)) {
		t.Errorf("a schema that is whole: %v", got)
	}
	nested := props(Sanitize(read(t, `{"type":"object","properties":{"dict_field":{"type":"object","additionalProperties":{"type":"object"}},`+
		`"bag":{"type":"array","items":{"type":"object"}}}}`)))
	if !reflect.DeepEqual(back(t, nested["dict_field"].(map[string]any)["additionalProperties"]), back(t, empty())) ||
		!reflect.DeepEqual(back(t, nested["bag"].(map[string]any)["items"]), back(t, empty())) {
		t.Errorf("additionalProperties and items: %v", nested)
	}
	if Key("~~~") != "___" || Key("") != "param" || Key(strings.Repeat("x", 70)) != strings.Repeat("x", 64) {
		t.Error("a key's fallback")
	}
	keyed := Sanitize(read(t, `{"type":"object","properties":{"issue_class~neq":{"type":"string"},"issue_class_neq":{"type":"string"}},`+
		`"required":["issue_class~neq"]}`))
	if _, has := props(keyed)["issue_class_neq_2"]; !has || !reflect.DeepEqual(back(t, keyed["required"]), []any{"issue_class_neq_2"}) {
		t.Errorf("a key that clashes: %v", keyed)
	}
	given := read(t, `{"type":"object","properties":{"owner":{"type":"string"},"repo":{"type":"string"},"organization":{"type":"string"}},`+
		`"dependentRequired":{"owner":["repo","organization"],"repo":["owner"]},"dependentSchemas":{"owner":{"type":"object"}}}`)
	saved := clone(given)
	dependent := Sanitize(given)
	if dep := dependent["dependentRequired"].(map[string]any); !reflect.DeepEqual(back(t, dep["owner"]), []any{"repo", "organization"}) ||
		!reflect.DeepEqual(back(t, dependent["dependentSchemas"].(map[string]any)["owner"]), back(t, empty())) || !reflect.DeepEqual(given, saved) {
		t.Errorf("dependencies: %v", dependent)
	}
	stripped := Sanitize(read(t, `{"type":"object","properties":{"a":{"type":"string"}},"anyOf":[{"required":["a"]}],"not":{"required":["b"]}}`))
	if _, has := stripped["anyOf"]; has {
		t.Error("anyOf kept at the top")
	}
	if _, has := stripped["not"]; has {
		t.Error("not kept at the top")
	}
	opts := Sanitize(read(t, `{"type":"object","properties":{"opts":{"type":"object","properties":{"k":{"type":"string"}}}}}`))
	if !reflect.DeepEqual(back(t, opts["required"]), []any{}) || !reflect.DeepEqual(back(t, props(opts)["opts"].(map[string]any)["required"]), []any{}) {
		t.Errorf("required of a built in tool: %v", opts)
	}
}

// A property that says it is required with a flag of its own joins its object's required under the key it is sent as, the parent keeping
// what it said, the input left as it was. What a schema holds as data is never changed
func TestSanitizeRequiredFlagsAndData(t *testing.T) {
	for _, required := range []string{`[]`, `["existing"]`} {
		given := read(t, `{"type":"object","required":`+required+`,"properties":{"existing":{"type":"string"},"nested":{"type":"array",`+
			`"items":{"properties":{"url path":{"required":true},"flag":{"type":"boolean","required":false}}}}}}`)
		original := clone(given)
		params := Sanitize(given)
		item := params["properties"].(map[string]any)["nested"].(map[string]any)["items"].(map[string]any)
		if !reflect.DeepEqual(back(t, item["required"]), []any{"url_path"}) {
			t.Errorf("lifted: %v", item["required"])
		}
		var want []any
		json.Unmarshal([]byte(required), &want)
		if !reflect.DeepEqual(back(t, params["required"]), want) || !reflect.DeepEqual(given, original) {
			t.Errorf("the parent's required: %v", params["required"])
		}
	}
	literal := `{"type":"object","required":true,"properties":{"x":{"required":false}}}`
	prop := read(t, `{"const":`+literal+`,"default":`+literal+`,"example":`+literal+`,"x-metadata":`+literal+`,"enum":[`+literal+`],"examples":[`+
		literal+`]}`)
	params := Sanitize(map[string]any{"type": "object", "properties": map[string]any{"value": clone(prop)}})
	if !reflect.DeepEqual(back(t, params["properties"].(map[string]any)["value"]), back(t, prop)) {
		t.Errorf("data changed: %v", params["properties"])
	}
}

// alpha's cases of unions: of constants made enums, of a branch and null made that branch nullable, default dropped beside $ref
func TestUnions(t *testing.T) {
	cases := []struct{ given, want string }{
		{`{"anyOf":[{"const":"red"},{"const":"green"},{"const":"blue"}]}`, `{"enum":["red","green","blue"],"type":"string"}`},
		{`{"oneOf":[{"const":1},{"const":2},{"const":3}]}`, `{"enum":[1,2,3],"type":"integer"}`},
		{`{"anyOf":[{"const":"a"},{"type":"string","minLength":3}]}`, `{"anyOf":[{"const":"a"},{"minLength":3,"type":"string"}]}`},
		{`{"anyOf":[{"const":"a"},{"const":1}]}`, `{"anyOf":[{"const":"a"},{"const":1}]}`},
		{`{"anyOf":[{"const":true},{"const":1}]}`, `{"anyOf":[{"const":true},{"const":1}]}`},
		{`{"anyOf":[{"const":true},{"const":false}]}`, `{"enum":[true,false],"type":"boolean"}`},
		{`{"title":"Color","description":"Pick a color","default":"red","anyOf":[{"const":"red"},{"const":"blue"}]}`,
			`{"default":"red","description":"Pick a color","enum":["red","blue"],"title":"Color","type":"string"}`},
		{`{"anyOf":[{"const":"a","title":"A","description":"first"},{"const":"b","type":"string"}]}`, `{"enum":["a","b"],"type":"string"}`},
		{`{"anyOf":[{"const":"a","type":"integer"},{"const":"b"}]}`, `{"anyOf":[{"const":"a","type":"integer"},{"const":"b"}]}`},
		{`{"anyOf":[{"const":"fast"},{"const":"slow"},{"type":"null"}],"default":null}`,
			`{"default":null,"enum":["fast","slow"],"nullable":true,"type":"string"}`},
	}
	for _, c := range cases {
		if got, _ := json.Marshal(CollapseConstUnions(read(t, c.given))); string(got) != c.want {
			t.Errorf("%s collapsed to %s, want %s", c.given, got, c.want)
		}
	}
	out := StripNullableUnions(read(t, `{"type":"object","properties":{"x":{"anyOf":[{"type":"string"},{"type":"null"}],"description":"d",`+
		`"default":"a"}}}`), true).(map[string]any)
	if x := out["properties"].(map[string]any)["x"].(map[string]any); x["type"] != "string" || x["nullable"] != true || x["description"] != "d" ||
		x["default"] != "a" {
		t.Errorf("a nullable union: %v", x)
	}
	if ref := StripNullableUnions(read(t, `{"anyOf":[{"$ref":"#/$defs/A"},{"type":"null"}],"default":1}`), true).(map[string]any); ref["default"] != nil {
		t.Errorf("default kept beside $ref: %v", ref)
	}
}

// The one pass every tool's parameters go through: legacy definitions moved with their references, a reference outside or to nothing taken
// out with nothing fetched, a pattern no checker reads dropped, a schema that can't be made valid sent as an object of any properties with
// why, and one whole sent as the very map it is
func TestMake(t *testing.T) {
	legacy := Make(read(t, `{"type":"object","properties":{"item":{"$ref":"#/definitions/Item"}},"definitions":{"Item":{"type":"object",`+
		`"properties":{"id":{"type":"string"}}}}}`))
	if legacy.Unfit != "" || legacy.Parameters["$defs"] == nil || legacy.Parameters["definitions"] != nil ||
		legacy.Parameters["properties"].(map[string]any)["item"].(map[string]any)["$ref"] != "#/$defs/Item" {
		t.Errorf("legacy definitions: %v %s", legacy.Parameters, legacy.Unfit)
	}
	outside := Make(read(t, `{"type":"object","properties":{"a":{"$ref":"https://example.com/schema.json","description":"far"},`+
		`"b":{"$ref":"#/$defs/Missing"}}}`))
	a := outside.Parameters["properties"].(map[string]any)["a"].(map[string]any)
	if outside.Unfit != "" || a["$ref"] != nil || a["description"] != "far" {
		t.Errorf("references that can't be followed: %v %s", outside.Parameters, outside.Unfit)
	}
	lookahead := Make(read(t, `{"type":"object","properties":{"code":{"type":"string","pattern":"^(?!x)[a-z]+$"}}}`))
	if code := lookahead.Parameters["properties"].(map[string]any)["code"].(map[string]any); lookahead.Unfit != "" || code["pattern"] != nil {
		t.Errorf("a pattern the checker can't read: %v %s", lookahead.Parameters, lookahead.Unfit)
	}
	broken := Make(read(t, `{"type":"object","description":"Broken","properties":{"a":{"type":"string","minLength":"three"}}}`))
	if broken.Unfit == "" || !reflect.DeepEqual(back(t, broken.Parameters), back(t, map[string]any{"type": "object", "properties": map[string]any{},
		"required": []any{}, "description": "Broken"})) {
		t.Errorf("a schema that can't be made valid: %v %q", broken.Parameters, broken.Unfit)
	}
	whole := map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []any{"path"}}
	tools := []map[string]any{{"type": "function", "function": map[string]any{"name": "read_file", "parameters": whole}},
		{"type": "function", "function": map[string]any{"name": "odd", "parameters": map[string]any{"type": "object",
			"properties": map[string]any{"a": map[string]any{"type": "string", "minLength": "x"}}}}}}
	sent, unfit := Definitions(tools)
	if reflect.ValueOf(sent[0]["function"].(map[string]any)["parameters"]).Pointer() != reflect.ValueOf(whole).Pointer() {
		t.Error("a whole schema was sent as a copy")
	}
	if unfit["odd"] == "" || len(unfit) != 1 {
		t.Errorf("the tools that can't be made valid: %v", unfit)
	}
}

// Each provider's own subset: Gemini's parameters field (type lists as branches with their own constraints, enums of numbers and booleans
// as text, required naming properties alone, keywords it does not take left out), Gemini's full JSON schema with its references in place,
// llama.cpp's grammar without patterns and formats, xAI's without enums of a slash
func TestProviderSubsets(t *testing.T) {
	gemini := Gemini(read(t, `{"type":"object","additionalProperties":false,"properties":{"v":{"type":["array","string","null"],`+
		`"items":{"type":"string"},"minLength":2},"n":{"type":"integer","enum":[1,2,2]},"b":{"type":"boolean","enum":[true]}},`+
		`"required":["v","gone"]}`))
	want := `{"properties":{"b":{"enum":["true"],"type":"boolean"},"n":{"enum":["1","2"],"type":"integer"},"v":{"anyOf":[{"items":` +
		`{"type":"string"},"type":"array"},{"type":"string"}],"minLength":2,"nullable":true}},"required":["v"],"type":"object"}`
	if got, _ := json.Marshal(gemini); string(got) != want {
		t.Errorf("Gemini's subset:\n got %s\nwant %s", got, want)
	}
	inlined := Inlined(read(t, `{"$schema":"x","type":"object","properties":{"item":{"$ref":"#/$defs/Item","description":"one"}},`+
		`"$defs":{"Item":{"type":"object","properties":{"id":{"type":"string"}}}}}`))
	if got, _ := json.Marshal(inlined); string(got) != `{"properties":{"item":{"description":"one","properties":{"id":{"type":"string"}},`+
		`"type":"object"}},"type":"object"}` {
		t.Errorf("Gemini's full schema: %s", got)
	}
	circular := read(t, `{"type":"object","properties":{"node":{"$ref":"#/$defs/Node"}},"$defs":{"Node":{"type":"object",`+
		`"properties":{"next":{"$ref":"#/$defs/Node"}}}}}`)
	if got := Inlined(circular); got["$defs"] == nil {
		t.Errorf("a circular reference was put in place: %v", got)
	}
	plain, changed := Plain(read(t, `{"type":"object","properties":{"q":{"type":"string","pattern":"^[a-z]+$"},"tz":{"type":"string",`+
		`"format":"date-time"}},"patternProperties":{"^x":{"type":"string"}}}`))
	if got, _ := json.Marshal(plain); !changed || string(got) != `{"properties":{"q":{"type":"string"},"tz":{"type":"string"}},"type":"object"}` {
		t.Errorf("llama.cpp's grammar: %s", got)
	}
	slashless, changed := Slashless(read(t, `{"type":"object","properties":{"model":{"type":"string","enum":["Qwen/Qwen3.5-0.8B","b"]},`+
		`"ok":{"type":"string","enum":["x","y"]}}}`))
	if got, _ := json.Marshal(slashless); !changed || string(got) != `{"properties":{"model":{"type":"string"},"ok":{"enum":["x","y"],`+
		`"type":"string"}},"type":"object"}` {
		t.Errorf("xAI's grammar: %s", got)
	}
	if _, changed := Slashless(read(t, `{"type":"object","properties":{"ok":{"type":"string","enum":["x"]}}}`)); changed {
		t.Error("a schema with no enum of a slash was changed")
	}
}

// The renames a call is read back through are the ones the sanitizer makes
func TestRenamesFollowTheSanitizer(t *testing.T) {
	given := read(t, `{"type":"object","properties":{"a b":{"type":"string"},"a_b":{"type":"string"},"ok":{"type":"string"}}}`)
	renames := Renames(given["properties"])
	if !reflect.DeepEqual(renames, map[string]string{"a b": "a_b_2"}) {
		t.Errorf("renames: %v", renames)
	}
	sent := Sanitize(given)["properties"].(map[string]any)
	if _, ok := sent["a_b_2"]; !ok {
		t.Errorf("the sanitizer sent %v", sent)
	}
}
