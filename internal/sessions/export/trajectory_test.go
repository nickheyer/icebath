package export

import (
	"strings"
	"testing"
)

// Verify that maskText masks token keys and credential numbers inside <tool_call> blocks
// while preserving tags, surrounding prose, and safe values.
func TestToolBlocksMaskKeysAndCredentialNumbers(t *testing.T) {
	token := "ghp_Zq7" + strings.Repeat("x9K", 11)
	text := `calling <tool_call>{"name": "login", "arguments": {"api_key": 918273645546372819, "` + token +
		`": "indexed", "port": 8080}}</tool_call> done`
	got := maskText(text, FileMask)
	if strings.Contains(got, "918273645546372819") {
		t.Errorf("credential number was not masked: %s", got)
	}
	if strings.Contains(got, token[6:len(token)-4]) {
		t.Errorf("token key was not masked: %s", got)
	}
	if !strings.HasPrefix(got, "calling <tool_call>") || !strings.HasSuffix(got, "</tool_call> done") {
		t.Errorf("surrounding text or tags changed: %s", got)
	}
	for _, kept := range []string{`"login"`, "8080", `"indexed"`} {
		if !strings.Contains(got, kept) {
			t.Errorf("safe value %s was dropped: %s", kept, got)
		}
	}
}
