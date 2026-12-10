package board

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestScrubbedMasksMetadataLeafByLeaf verifies that scrubbed redacts secrets in keys, nested maps, and slices while preserving safe values.
func TestScrubbedMasksMetadataLeafByLeaf(t *testing.T) {
	got := scrubbed(map[string]any{"deploy": map[string]any{"header": boardToken}, boardToken: "indexed", "note": "kept words",
		"count": 12, "paths": []string{"a.go", boardToken}})
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), boardMiddle) {
		t.Errorf("scrubbed metadata leaked token: %s", encoded)
	}
	for _, kept := range []string{`"note":"kept words"`, `"count":12`, `"indexed"`, `"paths":["a.go",`, `"deploy":{"header":`} {
		if !strings.Contains(string(encoded), kept) {
			t.Errorf("scrubbed metadata dropped %s: %s", kept, encoded)
		}
	}
	if empty := scrubbed(nil); empty == nil || len(empty) != 0 {
		t.Errorf("scrubbed(nil) = %v, want empty non-nil map", empty)
	}
}
