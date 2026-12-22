package references

import "testing"

// TestWrittenQuotesWhatWouldReadAsSyntax verifies that a written reference reads back as the path it was written from.
func TestWrittenQuotesWhatWouldReadAsSyntax(t *testing.T) {
	for path, want := range map[string]string{
		"notes/a.txt":       "@file:notes/a.txt",
		"notes/a.txt:12":    "@file:`notes/a.txt:12`",
		"notes/a.txt:12-20": "@file:`notes/a.txt:12-20`",
		"notes/a.txt:x":     "@file:notes/a.txt:x",
		"my notes.txt":      "@file:`my notes.txt`",
		"end.":              "@file:`end.`",
		"a(b).txt":          "@file:`a(b).txt`",
		"`tick` file.txt":   `@file:"` + "`tick` file.txt" + `"`,
		"`a\"b'` c":         "@file:`a\"b'`\\ c",
		"":                  "",
	} {
		if got := Written("@file:", path); got != want {
			t.Errorf("Written(%q) = %q, want %q", path, got, want)
		}
	}
	known := map[string]Prefix{"file": {Name: "file", Lines: true}}
	for _, path := range []string{"notes/a.txt:12", "my notes.txt", "a(b).txt", "end."} {
		refs := Parse("see "+Written("@file:", path)+" now", known)
		if len(refs) != 1 || refs[0].Target != path {
			t.Errorf("Parse(Written(%q)) = %+v, want the path back", path, refs)
		}
	}
}
