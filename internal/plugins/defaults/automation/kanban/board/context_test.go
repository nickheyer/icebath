package board

import (
	"strings"
	"testing"
)

// A token of a shape the redaction knows, and the part of it no masked form of it shows: all but its first six and its last four
// characters
var (
	boardToken  = "ghp_Zq7" + strings.Repeat("x9K", 11)
	boardMiddle = boardToken[6 : len(boardToken)-4]
)

// The metadata of a run a worker reads masks a token whatever key holds it, and one a key itself is, while the safe values beside it and
// its numbers stay. A token is masked before the line is cut, so the cut leaves no part of it no pattern knows. No metadata shows nothing
func TestWorkerContextMasksMetadataUnderAnyKey(t *testing.T) {
	line := contextMetadata(map[string]any{"deploy": map[string]any{"header": boardToken}, boardToken: "indexed", "note": "kept words",
		"count": 12})
	if !strings.HasPrefix(line, "_metadata_: `") || strings.Contains(line, boardMiddle) {
		t.Errorf("the metadata reads %q", line)
	}
	for _, kept := range []string{`"note": "kept words"`, `"count": 12`, `"indexed"`} {
		if !strings.Contains(line, kept) {
			t.Errorf("the metadata lost %s: %q", kept, line)
		}
	}
	cut := contextMetadata(map[string]any{"a": strings.Repeat("w", 4070), "b": boardToken})
	if !strings.Contains(cut, "[truncated, ") || strings.Contains(cut, boardToken[:10]) {
		t.Errorf("the cut metadata shows a part of the token: %q", cut[max(len(cut)-80, 0):])
	}
	if line := contextMetadata(nil); line != "" {
		t.Errorf("no metadata reads %q", line)
	}
}
