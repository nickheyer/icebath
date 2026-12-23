package sessions

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// walked returns all file paths under root as slash-separated relative paths.
func walked(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		found = append(found, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// keptTexts reads message Text fields from a JSONL file in order.
func keptTexts(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for line := range strings.SplitSeq(strings.TrimSuffix(string(data), "\n"), "\n") {
		var message sessionsv1.Message
		if err := protojson.Unmarshal([]byte(line), &message); err != nil {
			t.Fatalf("%s invalid JSON line %q: %v", path, line, err)
		}
		texts = append(texts, message.GetText())
	}
	return texts
}

// TestDivertRefusesIDsOutsideItsFolder verifies Divert rejects path-traversal IDs before creating directories or files.
func TestDivertRefusesIDsOutsideItsFolder(t *testing.T) {
	separator := string(filepath.Separator)
	for _, id := range []string{"../x", "../../escaped", "a/b", "/rooted", ".." + separator + "x", "a" + separator + "b",
		"x" + separator + ".." + separator + "y", " ../padded "} {
		root := t.TempDir()
		path, err := Divert(filepath.Join(root, "home"), id, &sessionsv1.Message{Text: "kept"})
		if err == nil || path != "" {
			t.Errorf("Divert(%q) = (%q, %v), want error", id, path, err)
		}
		if got := walked(t, root); len(got) != 0 {
			t.Errorf("Divert(%q) created %v", id, got)
		}
		if name, ok := (Filename{After: ".jsonl"}).For(strings.TrimSpace(id)); ok {
			t.Errorf("Filename.For(%q) accepted unsafe name %q", id, name)
		}
	}
}

// TestDivertKeepsMessages verifies Divert appends messages as JSON lines and ignores empty IDs or empty slices.
func TestDivertKeepsMessages(t *testing.T) {
	for _, id := range []string{"s1", "20261208_120000_abcdef", " padded ", "..", "a..b", "api-0123456789abcdef"} {
		dir := t.TempDir()
		trimmed := strings.TrimSpace(id)
		want := filepath.Join(dir, "set-aside", trimmed+".jsonl")
		path, err := Divert(dir, id, &sessionsv1.Message{Text: "first"}, &sessionsv1.Message{Text: "second"})
		if err != nil || path != want {
			t.Fatalf("Divert(%q) = (%q, %v), want %q", id, path, err, want)
		}
		if again, err := Divert(dir, id, &sessionsv1.Message{Text: "third"}); err != nil || again != want {
			t.Fatalf("second Divert(%q) = (%q, %v), want %q", id, again, err, want)
		}
		if got := keptTexts(t, path); !slices.Equal(got, []string{"first", "second", "third"}) {
			t.Errorf("keptTexts(%q) = %q, want [first second third]", id, got)
		}
		if got := setAsideIn(dir).Paths(trimmed); !slices.Equal(got, []string{want}) {
			t.Errorf("setAsideIn.Paths(%q) = %v, want [%q]", id, got, want)
		}
		if got := walked(t, dir); !slices.Equal(got, []string{"set-aside/" + trimmed + ".jsonl"}) {
			t.Errorf("Divert(%q) created %v", id, got)
		}
	}
	for _, c := range []struct {
		id       string
		messages []*sessionsv1.Message
	}{{"", []*sessionsv1.Message{{Text: "kept"}}}, {"   ", []*sessionsv1.Message{{Text: "kept"}}}, {"s1", nil}} {
		dir := t.TempDir()
		if path, err := Divert(dir, c.id, c.messages...); path != "" || err != nil {
			t.Errorf("Divert(%q, %d msgs) = (%q, %v), want empty", c.id, len(c.messages), path, err)
		}
		if got := walked(t, dir); len(got) != 0 {
			t.Errorf("Divert(%q, %d msgs) created %v", c.id, len(c.messages), got)
		}
	}
}

// TestFilenameFor verifies Filename.For formats valid IDs and rejects unsafe names.
func TestFilenameFor(t *testing.T) {
	cases := []struct {
		name Filename
		id   string
		want string
		ok   bool
	}{
		{Filename{After: ".jsonl"}, "s1", "s1.jsonl", true},
		{Filename{Before: "session_", After: ".json"}, "s1", "session_s1.json", true},
		{Filename{After: ".trace.jsonl"}, "a_b", "a_b.trace.jsonl", true},
		{Filename{After: ".jsonl"}, "../s1", "../s1.jsonl", false},
		{Filename{Before: "session_", After: ".json"}, "/s1", "session_/s1.json", false},
		{Filename{After: ".trace.jsonl"}, "a/b", "a/b.trace.jsonl", false},
		{Filename{}, "..", "..", false},
		{Filename{}, "", "", false},
	}
	for _, c := range cases {
		if got, ok := c.name.For(c.id); got != c.want || ok != c.ok {
			t.Errorf("%+v.For(%q) = (%q, %v), want (%q, %v)", c.name, c.id, got, ok, c.want, c.ok)
		}
	}
}
