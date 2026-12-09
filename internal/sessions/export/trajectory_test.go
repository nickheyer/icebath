package export

import (
	"strings"
	"testing"
)

// A tool block of a trajectory keeps no credential: a key that is a token is masked as any text a model wrote, and a number under a key
// that names a credential, which the field by field pass leaves, is masked when the block is masked again leaf by leaf. The text around
// the block, its tags and the safe values in it stay
func TestToolBlocksMaskKeysAndCredentialNumbers(t *testing.T) {
	token := "ghp_Zq7" + strings.Repeat("x9K", 11)
	text := `calling <tool_call>{"name": "login", "arguments": {"api_key": 918273645546372819, "` + token +
		`": "indexed", "port": 8080}}</tool_call> done`
	got := maskText(text, FileMask)
	if strings.Contains(got, "918273645546372819") {
		t.Errorf("the credential number survived: %s", got)
	}
	if strings.Contains(got, token[6:len(token)-4]) {
		t.Errorf("the token a key is survived: %s", got)
	}
	if !strings.HasPrefix(got, "calling <tool_call>") || !strings.HasSuffix(got, "</tool_call> done") {
		t.Errorf("the text around the block changed: %s", got)
	}
	for _, kept := range []string{`"login"`, "8080", `"indexed"`} {
		if !strings.Contains(got, kept) {
			t.Errorf("the block lost %s: %s", kept, got)
		}
	}
}
