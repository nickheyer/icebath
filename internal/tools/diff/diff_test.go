package diff

import (
	"slices"
	"strings"
	"testing"
)

func TestUnifiedDiffsReadBack(t *testing.T) {
	for _, c := range []struct {
		name, before, after string
		// Substrings expected in the formatted diff.
		holds []string
	}{
		{name: "a line changed", before: "one\ntwo\nthree\n", after: "one\n2\nthree\n", holds: []string{"@@ -1,3 +1,3 @@\n", "-two\n+2\n"}},
		{name: "no line end before", before: "one\ntwo", after: "one\ntwo\n", holds: []string{"-two\n" + NoNewline + "\n+two\n"}},
		{name: "no line end after", before: "one\ntwo\n", after: "one\n2", holds: []string{"+2\n" + NoNewline + "\n"}},
		{name: "no line end either way", before: "one", after: "uno", holds: []string{"-one\n" + NoNewline + "\n+uno\n" + NoNewline + "\n"}},
		{name: "lines that start like headers", before: "-- old note\nkeep\n++ old mark\n", after: "-- new note\nkeep\n++ new mark\n",
			holds: []string{"--- old note\n", "+++ new mark\n"}},
		{name: "line ends of windows", before: "one\r\ntwo\r\n", after: "one\r\n2\r\n", holds: []string{"-two\r\n+2\r\n"}},
		{name: "far apart", before: numbered(1, 40, nil), after: numbered(1, 40, map[int]string{3: "three", 30: "thirty"}),
			holds: []string{"@@ -1,6 +1,6 @@\n", "@@ -27,7 +27,7 @@\n"}},
		{name: "lines put in at the start", before: "b\n", after: "a\nb\n", holds: []string{"@@ -1 +1,2 @@\n"}},
		{name: "everything taken out", before: "a\nb\n", after: "", holds: []string{"@@ -1,2 +0,0 @@\n"}},
	} {
		text := Files(c.before, c.after, "notes.txt")
		for _, part := range c.holds {
			if !strings.Contains(text, part) {
				t.Errorf("%s: diff missing %q:\n%s", c.name, part, text)
			}
		}
		files := Parse(text)
		if len(files) != 1 || files[0].From != "a/notes.txt" || files[0].To != "b/notes.txt" || files[0].Name() != "notes.txt" {
			t.Fatalf("%s: the diff was read as %+v", c.name, files)
		}
		// Verify forward and reverse hunk application.
		if got, ok := Apply(c.before, files[0].Hunks, false); !ok || got != c.after {
			t.Errorf("%s: applied, the diff gives %q (%v), not %q", c.name, got, ok, c.after)
		}
		if got, ok := Apply(c.after, files[0].Hunks, true); !ok || got != c.before {
			t.Errorf("%s: taken back, the diff gives %q (%v), not %q", c.name, got, ok, c.before)
		}
	}
	if text := Files("same\n", "same\n", "notes.txt"); text != "" {
		t.Errorf("equal texts differ by %q", text)
	}
	if _, ok := Apply("other\ntext\n", Parse(Files("one\ntwo\n", "one\n2\n", "n"))[0].Hunks, false); ok {
		t.Error("Apply succeeded on mismatched text")
	}
}

// numbered generates lines first..last with optional per-line overrides.
func numbered(first, last int, reworded map[int]string) string {
	var out strings.Builder
	for n := first; n <= last; n++ {
		if word, ok := reworded[n]; ok {
			out.WriteString(word)
			out.WriteByte('\n')
			continue
		}
		out.WriteString("line ")
		out.WriteRune(rune('a' + n%26))
		out.WriteRune(rune('a' + n/26))
		out.WriteByte('\n')
	}
	return out.String()
}

func TestDiffsOfSeveralFiles(t *testing.T) {
	text := strings.Join([]string{
		Files("-- one\n", "-- uno\n", "a.sql"),
		"# Moved: old.txt -> new.txt",
		Unified(nil, Lines("fresh\nfile"), "/dev/null", "b/made.txt", 3),
		Unified(Lines("gone\n"), nil, "a/dropped.txt", "/dev/null", 3),
		"--- /dev/null\n+++ b/headless.txt\n+no head\n+at all",
	}, "\n")
	files := Parse(text)
	var names []string
	for _, file := range files {
		names = append(names, file.Name()+"|"+strings.Join(file.Notes, ";"))
	}
	if want := []string{"a.sql|", "|# Moved: old.txt -> new.txt", "made.txt|", "dropped.txt|", "headless.txt|"}; !slices.Equal(names, want) {
		t.Fatalf("the files read are %q, not %q", names, want)
	}
	if before, after := files[0].Hunks[0].Texts(); before != "-- one\n" || after != "-- uno\n" {
		t.Errorf("dash-prefixed line parsed as %q -> %q", before, after)
	}
	if before, after := files[2].Hunks[0].Texts(); before != "" || after != "fresh\nfile" || files[2].From != "/dev/null" {
		t.Errorf("created file parsed as %q -> %q", before, after)
	}
	if before, after := files[3].Hunks[0].Texts(); before != "gone\n" || after != "" || files[3].To != "/dev/null" {
		t.Errorf("deleted file parsed as %q -> %q", before, after)
	}
	if before, after := files[4].Hunks[0].Texts(); before != "" || after != "no head\nat all" || files[4].Hunks[0].Head != "" {
		t.Errorf("headless hunk parsed as %q -> %q", before, after)
	}
}

// TestKindsOfDiffLines verifies the line classification: headers, a counted hunk whose "---" and "+++" lines are hunk lines, a note
// after a hunk line, and a combined diff's hunk with no counts.
func TestKindsOfDiffLines(t *testing.T) {
	lines := strings.Split(strings.Join([]string{
		"diff --git a/a.sql b/a.sql",
		"index 1111111..2222222 100644",
		"--- a/a.sql",
		"+++ b/a.sql",
		"@@ -1,3 +1,3 @@ create table",
		" keep",
		"--- a note that goes",
		"+++ a note that comes",
		"",
		`\ No newline at end of file`,
		"diff --git a/b.txt b/b.txt",
		"new file mode 100644",
		"--- /dev/null",
		"+++ b/b.txt",
		"@@@ -1 -1 +1,2 @@@",
		"+ merged",
		"- gone",
		"--- a/c.txt",
		"+++ b/c.txt",
	}, "\n"), "\n")
	want := []Kind{Header, Header, Header, Header, Head, Context, Removed, Added, Context, Note, Header, Header, Header, Header, Head, Added, Removed,
		Header, Header}
	if got := Kinds(lines); !slices.Equal(got, want) {
		t.Errorf("the lines are\n%v, not\n%v", got, want)
	}
}
