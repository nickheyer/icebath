package memory

import (
	"testing"
)

// TestEveryToolDeclaresWhatItsResultHolds verifies that each ByteRover tool declares the JSON Schema for its result, so a client reads
// whether a search found anything or was cut from fields instead of from marker text.
func TestEveryToolDeclaresWhatItsResultHolds(t *testing.T) {
	want := map[string][]string{Query: {"result", "found", "cut", "error", "hint"}, Curate: {"result", "error", "hint"},
		Status: {"status", "error"}}
	listed := (kinds{}).Kinds()
	if len(listed) != 1 || len(listed[0].Tools) != len(want) {
		t.Fatalf("Kinds() = %+v, want one kind with %d tools", listed, len(want))
	}
	for _, def := range listed[0].Tools {
		properties, _ := def.Returns["properties"].(map[string]any)
		if def.Returns["type"] != "object" || len(properties) != len(want[def.Name]) {
			t.Errorf("%s Returns = %v, want an object with %v", def.Name, def.Returns, want[def.Name])
		}
		for _, field := range want[def.Name] {
			if properties[field] == nil {
				t.Errorf("%s Returns lacks %s", def.Name, field)
			}
		}
	}
}
