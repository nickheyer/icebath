package schema

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func decoded(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStrictKeepsOnlyTheCoreWithConstraintsInTheDescription(t *testing.T) {
	params := decoded(t, `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","title":"Args","additionalProperties":false,
		"properties":{
			"path":{"type":"string","description":"File to read","minLength":1,"pattern":"^/","x-internal":true},
			"mode":{"const":"fast"},
			"count":{"type":["integer","null"],"minimum":0,"maximum":10,"default":3},
			"level":{"enum":[1,2,3]},
			"tags":{"type":"array"},
			"opts":{"$ref":"#/$defs/opts"}
		},
		"required":["path","missing","path"],
		"$defs":{"opts":{"type":"object","properties":{"deep":{"type":"boolean"}},"required":["deep"]}}}`)
	got := Strict(params, Strictness{})
	props := got["properties"].(map[string]any)
	path := props["path"].(map[string]any)
	if path["type"] != "string" || path["description"] != "File to read (pattern: ^/; minLength: 1)" || len(path) != 2 {
		t.Errorf("a constrained string is %v", path)
	}
	if mode := props["mode"].(map[string]any); !reflect.DeepEqual(mode["enum"], []any{"fast"}) || mode["type"] != "string" {
		t.Errorf("a constant is %v", mode)
	}
	count := props["count"].(map[string]any)
	if count["type"] != "integer" || count["nullable"] != true || !strings.Contains(count["description"].(string), "minimum: 0; maximum: 10; default: 3") {
		t.Errorf("a nullable bounded integer is %v", count)
	}
	if level := props["level"].(map[string]any); level["enum"] != nil || level["description"] != "(one of: 1, 2, 3)" {
		t.Errorf("an enum of numbers is %v", level)
	}
	if tags := props["tags"].(map[string]any); !reflect.DeepEqual(tags["items"], map[string]any{"type": "string"}) {
		t.Errorf("an array without items is %v", tags)
	}
	opts := props["opts"].(map[string]any)
	if opts["type"] != "object" || !reflect.DeepEqual(opts["required"], []any{"deep"}) {
		t.Errorf("a ref put in place is %v", opts)
	}
	if !reflect.DeepEqual(got["required"], []any{"path"}) {
		t.Errorf("required is %v", got["required"])
	}
	for _, key := range []string{"$schema", "title", "additionalProperties", "$defs"} {
		if _, kept := got[key]; kept {
			t.Errorf("%s was kept", key)
		}
	}
}

func TestStrictMergesAllOfAndKeepsOrFlattensUnions(t *testing.T) {
	params := decoded(t, `{"allOf":[{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]},
		{"properties":{"b":{"anyOf":[{"type":"null"},{"type":"string"},{"type":"object","properties":{"c":{"type":"number"}}}]}}}]}`)
	kept := Strict(params, Strictness{})
	props := kept["properties"].(map[string]any)
	if props["a"] == nil || props["b"] == nil || !reflect.DeepEqual(kept["required"], []any{"a"}) {
		t.Fatalf("allOf merged into %v", kept)
	}
	b := props["b"].(map[string]any)
	if branches, _ := b["anyOf"].([]any); len(branches) != 2 || b["nullable"] != true {
		t.Errorf("a union is %v", b)
	}
	flat := Strict(params, Strictness{Flatten: true})
	b = flat["properties"].(map[string]any)["b"].(map[string]any)
	if b["anyOf"] != nil || b["type"] != "object" || b["nullable"] != true || b["properties"] == nil {
		t.Errorf("a flattened union is %v", b)
	}
}

func TestPlaceholdersAreGivenAndTakenBack(t *testing.T) {
	empty := Strict(map[string]any{"type": "object"}, Strictness{Placeholders: true})
	if reason := empty["properties"].(map[string]any)["reason"].(map[string]any); reason["description"] != ReasonPlaceholder ||
		!reflect.DeepEqual(empty["required"], []any{"reason"}) {
		t.Errorf("a tool that takes nothing is %v", empty)
	}
	params := decoded(t, `{"type":"object","properties":{"name":{"type":"string"},"opts":{"type":"object","properties":{"x":{"type":"string"}}},
		"items":{"type":"array","items":{"type":"object","properties":{}}}},"required":["name"]}`)
	placed := Strict(params, Strictness{Placeholders: true})
	props := placed["properties"].(map[string]any)
	if _, ok := props["_"]; ok {
		t.Error("an object something requires was given a placeholder")
	}
	opts := props["opts"].(map[string]any)
	if opts["properties"].(map[string]any)["_"] == nil || !reflect.DeepEqual(opts["required"], []any{"_"}) {
		t.Errorf("a nested object nothing requires is %v", opts)
	}
	args := map[string]any{"name": "n", "opts": map[string]any{"x": "y", "_": true}, "items": []any{map[string]any{"_": true}}}
	got := Unplaced(placed, args)
	want := map[string]any{"name": "n", "opts": map[string]any{"x": "y"}, "items": []any{map[string]any{}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the call's arguments are %v, not %v", got, want)
	}
	if args["opts"].(map[string]any)["_"] != true {
		t.Error("the arguments given were changed")
	}
	if got := Unplaced(empty, map[string]any{"reason": "because"}); len(got) != 0 {
		t.Errorf("the reason of a tool that takes nothing stayed: %v", got)
	}
	if got := Unplaced(Strict(params, Strictness{}), map[string]any{"name": "n", "_": true}); got["_"] != true {
		t.Error("a field no placeholder declared was taken out")
	}
}
