package export

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify a manifest entry noted after a process died partway through noting one is read on its own: the cut line is closed off, so
// the entry does not join it as one line no reader of the manifest can take apart.
func TestAManifestEntryAfterACutLineIsKept(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, manifest), []byte(`{"format":"markdown","pa`), 0o644); err != nil {
		t.Fatal(err)
	}
	line, err := ManifestLine(&sessionsv1.Session{Id: "s1"}, nil, "markdown", "s1.md", 2, []byte("text"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := (&run{ctx: context.Background()}).note(dir, line); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, manifest))
	if err != nil {
		t.Fatal(err)
	}
	var sessions []string
	for raw := range strings.SplitSeq(string(data), "\n") {
		var entry struct {
			Session string `json:"session_id"`
		}
		if json.Unmarshal([]byte(raw), &entry) == nil {
			sessions = append(sessions, entry.Session)
		}
	}
	if len(sessions) != 1 || sessions[0] != "s1" {
		t.Errorf("the manifest around a cut line reads as entries for %q, want the entry for s1", sessions)
	}
}
