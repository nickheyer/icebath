package footer

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNeutralBackticksBarePathsOnce(t *testing.T) {
	cases := map[string]string{
		"wrote /etc/passwd.txt and ~/notes/a.md": "wrote `/etc/passwd.txt` and `~/notes/a.md`",
		"already `/tmp/x.log` here":              "already `/tmp/x.log` here",
		`see C:\Users\me\file.txt`:               "see `C:\\Users\\me\\file.txt`",
		"no path here":                           "no path here",
		"url https://example.com/a.html":         "url https://example.com/a.html",
		"":                                       "",
	}
	for in, want := range cases {
		if got := Neutral(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestFooterListsEveryFailedFile(t *testing.T) {
	if got := Text(&Record{}); got != "" {
		t.Fatalf("empty: %q", got)
	}
	failed := &Record{}
	for i := range 12 {
		failed.Failed("/repo/f"+string(rune('a'+i))+".py", Failure{Tool: "write_file", Preview: " denied /etc/x.conf "})
	}
	failed.Failed("/repo/fa.py", Failure{Tool: "patch", Preview: "second error is ignored"})
	lines := strings.Split(Text(failed), "\n")
	if len(lines) != 13 || !strings.Contains(lines[0], "12 file edit(s) FAILED") {
		t.Fatalf("footer lines: %d %q", len(lines), lines[0])
	}
	if lines[1] != "  • `/repo/fa.py`: [write_file] denied `/etc/x.conf`" {
		t.Fatalf("entry: %q", lines[1])
	}
	if lines[12] != "  • `/repo/fl.py`: [write_file] denied `/etc/x.conf`" {
		t.Fatalf("last entry: %q", lines[12])
	}
	blank := &Record{}
	blank.Failed("rel.txt", Failure{})
	if got := Text(blank); !strings.HasSuffix(got, "  • `rel.txt`: [patch] failed") {
		t.Fatalf("defaults: %q", got)
	}
}

func TestFirstFailureStaysUntilALaterSuccess(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "notes.md")
	identity := Identity("notes.md", dir, "/home/x")
	r := &Record{}
	r.Failed("notes.md", Failure{Tool: "write_file", Preview: Preview(`{"error": "denied"}`), Identity: identity, Stat: StatOf(target)})
	r.Failed("notes.md", Failure{Tool: "patch", Preview: "later"})
	if failure, ok := r.Get("notes.md"); !ok || failure.Tool != "write_file" || failure.Preview != "denied" || failure.Stat != nil {
		t.Fatalf("%+v", failure)
	}
	if still := r.Still(StatOf); still.Len() != 1 {
		t.Fatal("untouched file should remain in Still()")
	}
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if still := r.Still(StatOf); still.Len() != 0 {
		t.Fatal("modified file should be excluded from Still()")
	}
	r.Landed([]string{Identity(target, "/elsewhere", "/home/x")})
	if r.Len() != 0 {
		t.Fatalf("Landed() did not clear failure: %v", r.Paths())
	}
}

func TestIdentityAndPreview(t *testing.T) {
	home := string(filepath.Separator) + "home"
	if Identity("~/a/../b.txt", "/work", home) != Identity(filepath.Join(home, "b.txt"), "", home) {
		t.Fatal("home not expanded")
	}
	if runtime.GOOS == "linux" && Identity("A.txt", "/w", home) == Identity("a.txt", "/w", home) {
		t.Fatal("case should be preserved on linux")
	}
	long := strings.Repeat("x ", 200)
	if got := Preview(long); got != strings.TrimSpace(long) {
		t.Fatalf("%d %q", len([]rune(got)), got)
	}
	if got := Preview("{\"error\": \"Could not find a match\\nfor old_string\"}"); got != "Could not find a match for old_string" {
		t.Fatalf("%q", got)
	}
	if got := Preview("plain\ttext  failure"); got != "plain text failure" {
		t.Fatalf("%q", got)
	}
}
