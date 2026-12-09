package board

import (
	"encoding/json"
	"strings"
	"testing"
)

// The metadata a worker hands over is masked leaf by leaf before the board keeps it: a token under any key, nested or in a list, and a key
// that is one, while the safe values beside them keep their shape. No metadata keeps an empty object
func TestScrubbedMasksMetadataLeafByLeaf(t *testing.T) {
	got := scrubbed(map[string]any{"deploy": map[string]any{"header": boardToken}, boardToken: "indexed", "note": "kept words",
		"count": 12, "paths": []string{"a.go", boardToken}})
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), boardMiddle) {
		t.Errorf("the kept metadata shows the token: %s", encoded)
	}
	for _, kept := range []string{`"note":"kept words"`, `"count":12`, `"indexed"`, `"paths":["a.go",`, `"deploy":{"header":`} {
		if !strings.Contains(string(encoded), kept) {
			t.Errorf("the kept metadata lost %s: %s", kept, encoded)
		}
	}
	if empty := scrubbed(nil); empty == nil || len(empty) != 0 {
		t.Errorf("no metadata keeps %v", empty)
	}
}
