package sessions

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// walked returns every file under root, relative to root with forward slashes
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

// keptTexts returns the text of each message that the set-aside file at path keeps, in file order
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
			t.Fatalf("%s has the line %q: %v", path, line, err)
		}
		texts = append(texts, message.GetText())
	}
	return texts
}

// TestDivertRefusesIDsOutsideItsFolder checks that an id with a separator or a parent step makes Divert refuse before it writes
// anything, so no file lands outside the set-aside folder and no folder is made.
func TestDivertRefusesIDsOutsideItsFolder(t *testing.T) {
	separator := string(filepath.Separator)
	for _, id := range []string{"../x", "../../escaped", "a/b", "/rooted", ".." + separator + "x", "a" + separator + "b",
		"x" + separator + ".." + separator + "y", " ../padded "} {
		root := t.TempDir()
		path, err := Divert(filepath.Join(root, "home"), id, &sessionsv1.Message{Text: "kept"})
		if err == nil || path != "" {
			t.Errorf("Divert(%q) gives %q and %v, want a refusal", id, path, err)
		}
		if got := walked(t, root); len(got) != 0 {
			t.Errorf("Divert(%q) wrote %v", id, got)
		}
		if name, ok := (Filename{After: ".jsonl"}).For(strings.TrimSpace(id)); ok {
			t.Errorf("the set-aside file for %q is %q, which is not refused", id, name)
		}
	}
}

// TestDivertKeepsMessages checks the file that Divert appends to for each id it accepts: the file the delete step removes, one JSON
// line for each message, and every later call appending to it.
func TestDivertKeepsMessages(t *testing.T) {
	for _, id := range []string{"s1", "20261208_120000_abcdef", " padded ", "..", "a..b", "api-0123456789abcdef"} {
		dir := t.TempDir()
		trimmed := strings.TrimSpace(id)
		want := filepath.Join(dir, "set-aside", trimmed+".jsonl")
		path, err := Divert(dir, id, &sessionsv1.Message{Text: "first"}, &sessionsv1.Message{Text: "second"})
		if err != nil || path != want {
			t.Fatalf("Divert(%q) gives %q and %v, want %q", id, path, err, want)
		}
		if again, err := Divert(dir, id, &sessionsv1.Message{Text: "third"}); err != nil || again != want {
			t.Fatalf("Divert(%q) again gives %q and %v, want %q", id, again, err, want)
		}
		if got := keptTexts(t, path); !slices.Equal(got, []string{"first", "second", "third"}) {
			t.Errorf("the set-aside file for %q keeps %q", id, got)
		}
		if got := setAsideIn(dir).Paths(trimmed); !slices.Equal(got, []string{want}) {
			t.Errorf("the set-aside layout lists %v for %q, want %q", got, id, want)
		}
		if got := walked(t, dir); !slices.Equal(got, []string{"set-aside/" + trimmed + ".jsonl"}) {
			t.Errorf("Divert(%q) wrote %v", id, got)
		}
	}
	for _, c := range []struct {
		id       string
		messages []*sessionsv1.Message
	}{{"", []*sessionsv1.Message{{Text: "kept"}}}, {"   ", []*sessionsv1.Message{{Text: "kept"}}}, {"s1", nil}} {
		dir := t.TempDir()
		if path, err := Divert(dir, c.id, c.messages...); path != "" || err != nil {
			t.Errorf("Divert(%q) with %d messages gives %q and %v, want nothing", c.id, len(c.messages), path, err)
		}
		if got := walked(t, dir); len(got) != 0 {
			t.Errorf("Divert(%q) with %d messages wrote %v", c.id, len(c.messages), got)
		}
	}
}

// TestFilenameFor checks the file name written around a session id, and that an id leaving the folder is refused for every name.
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
			t.Errorf("%+v.For(%q) = %q, %v, want %q, %v", c.name, c.id, got, ok, c.want, c.ok)
		}
	}
}
