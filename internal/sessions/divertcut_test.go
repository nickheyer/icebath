package sessions

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify messages set aside after a process died partway through setting one aside are each kept whole: the cut line is closed off,
// so the first message set aside next is read on its own instead of joining the cut line and being lost with it.
func TestMessagesSetAsideAfterACutLineAreKept(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	path, err := Divert(home, "s1", &sessionsv1.Message{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"text":"cu`)
	f.Close()
	if _, err := Divert(home, "s1", &sessionsv1.Message{Text: "second"}, &sessionsv1.Message{Text: "third"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for line := range strings.SplitSeq(string(data), "\n") {
		var message sessionsv1.Message
		if protojson.Unmarshal([]byte(line), &message) == nil {
			kept = append(kept, message.GetText())
		}
	}
	if !slices.Equal(kept, []string{"first", "second", "third"}) {
		t.Errorf("the messages set aside around a cut line read as %q, want first, second and third", kept)
	}
}
