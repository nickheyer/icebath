package board

import (
	"strings"
	"testing"
)

// Test fixture token matching redaction patterns and its sensitive middle substring.
var (
	boardToken  = "ghp_Zq7" + strings.Repeat("x9K", 11)
	boardMiddle = boardToken[6 : len(boardToken)-4]
)

// TestWorkerContextMasksMetadataUnderAnyKey verifies secret redaction before truncation in worker context metadata.
func TestWorkerContextMasksMetadataUnderAnyKey(t *testing.T) {
	line := contextMetadata(map[string]any{"deploy": map[string]any{"header": boardToken}, boardToken: "indexed", "note": "kept words",
		"count": 12})
	if !strings.HasPrefix(line, "_metadata_: `") || strings.Contains(line, boardMiddle) {
		t.Errorf("unexpected metadata output: %q", line)
	}
	for _, kept := range []string{`"note": "kept words"`, `"count": 12`, `"indexed"`} {
		if !strings.Contains(line, kept) {
			t.Errorf("metadata dropped expected content %s: %q", kept, line)
		}
	}
	cut := contextMetadata(map[string]any{"a": strings.Repeat("w", 4070), "b": boardToken})
	if !strings.Contains(cut, "[truncated, ") || strings.Contains(cut, boardToken[:10]) {
		t.Errorf("truncated metadata leaked token prefix: %q", cut[max(len(cut)-80, 0):])
	}
	if line := contextMetadata(nil); line != "" {
		t.Errorf("contextMetadata(nil) = %q, want empty", line)
	}
}
