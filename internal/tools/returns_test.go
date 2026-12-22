package tools

import (
	"encoding/json"
	"slices"
	"testing"
	"time"
)

// shapedFile is a saved file inside a shaped result.
type shapedFile struct {
	Path string `json:"path" tools:"saved"`
	Size int64  `json:"size,omitempty"`
}

// shapedKind is embedded in shapedResult, which takes its fields.
type shapedKind struct {
	Kind string `json:"kind"`
}

// shapedResult holds every kind of field Shape reads.
type shapedResult struct {
	shapedKind
	Output string          `json:"output" about:"What the command printed."`
	Code   *int            `json:"exit_code"`
	Note   *string         `json:"note,omitempty"`
	Files  []string        `json:"files,omitempty" tools:"saved"`
	File   shapedFile      `json:"file"`
	Many   []shapedFile    `json:"many"`
	Tags   map[string]int  `json:"tags"`
	At     time.Time       `json:"at"`
	Raw    json.RawMessage `json:"raw"`
	Data   []byte          `json:"data"`
	Any    any             `json:"any"`
	Count  int             `json:"count,string"`
	Hidden string          `json:"-"`
	Self   *shapedResult   `json:"self,omitempty"`
}

// TestShapeDescribesWhatJSONWrites verifies that the schema Shape derives from a result type names every field as encoding/json
// writes it, requires exactly the fields JSON always writes, marks the saved files, and reads the types that write their own JSON by
// what they write.
func TestShapeDescribesWhatJSONWrites(t *testing.T) {
	shape := Shape(shapedResult{})
	properties, _ := shape["properties"].(map[string]any)
	field := func(name string) map[string]any {
		got, _ := properties[name].(map[string]any)
		return got
	}
	required, _ := shape["required"].([]string)
	want := []string{"any", "at", "count", "data", "exit_code", "file", "kind", "many", "output", "raw", "tags"}
	if !slices.Equal(required, want) {
		t.Errorf("required = %v, want %v", required, want)
	}
	if _, hidden := properties["Hidden"]; hidden || len(properties) != 14 {
		t.Errorf("properties = %v", properties)
	}
	if kinds, _ := field("exit_code")["type"].([]any); !slices.Equal(kinds, []any{"integer", "null"}) {
		t.Errorf("exit_code = %v, want an integer that can be null", field("exit_code"))
	}
	if field("note")["type"] != "string" || field("output")["description"] != "What the command printed." {
		t.Errorf("note = %v, output = %v", field("note"), field("output"))
	}
	if items, _ := field("files")["items"].(map[string]any); items["format"] != SavedFormat {
		t.Errorf("files = %v, want saved files", field("files"))
	}
	inner, _ := field("file")["properties"].(map[string]any)
	if path, _ := inner["path"].(map[string]any); path["format"] != SavedFormat {
		t.Errorf("file = %v, want its path a saved file", field("file"))
	}
	if field("at")["format"] != "date-time" || len(field("raw")) != 0 || len(field("any")) != 0 || field("data")["contentEncoding"] != "base64" ||
		field("count")["type"] != "string" || field("self")["type"] != "object" {
		t.Errorf("at = %v, raw = %v, any = %v, data = %v, count = %v, self = %v", field("at"), field("raw"), field("any"), field("data"),
			field("count"), field("self"))
	}
	if values, _ := field("tags")["additionalProperties"].(map[string]any); values["type"] != "integer" {
		t.Errorf("tags = %v", field("tags"))
	}
	var decoded any
	if err := json.Unmarshal([]byte(`{"files":["/a/1.txt"],"file":{"path":"/a/2.txt"},"many":[{"path":""},{"path":"/a/3.txt"}],"output":"x"}`),
		&decoded); err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, file := range declaredFiles(shape, decoded) {
		found = append(found, file.GetField()+"="+file.GetPath())
	}
	if want := []string{"file.path=/a/2.txt", "files.0=/a/1.txt", "many.1.path=/a/3.txt"}; !slices.Equal(found, want) {
		t.Errorf("declared files = %v, want %v", found, want)
	}
	if display := (Def{Returns: shape}).ProtoDisplay(); display.GetReturns() == nil {
		t.Error("a derived schema did not reach ToolDisplay.returns")
	}
}
