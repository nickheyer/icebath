package tools

import (
	"strings"
	"testing"
)

// browser_type shows its calls with the text it types masked wherever a call is shown, a key and a password the vault filled alike, and
// the other Camofox tools show theirs as written
func TestTypeShowsItsCallsMasked(t *testing.T) {
	s := filledScope(t)
	key := "ghp_ABCDEFGHIJ1234567890"
	written := `{"ref": "@e3", "text": "` + key + ` then ` + typedPassword + `"}`
	found := false
	for _, def := range (&registrant{}).Tools() {
		if def.Name != Type {
			if def.Shown != nil {
				t.Errorf("%s, which types nothing, masks its calls", def.Name)
			}
			continue
		}
		found = true
		shown := def.ShownArguments(s.cfg, written)
		if def.Shown == nil || strings.Contains(shown, key) || strings.Contains(shown, typedPassword) || !strings.Contains(shown, `"ref":"@e3"`) {
			t.Errorf("browser_type shows %s", shown)
		}
	}
	if !found {
		t.Fatal("no browser_type tool")
	}
}
