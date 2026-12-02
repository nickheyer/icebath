package languages

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Folder of the Go files the guard is proved on, read as a tree of their own
const guardDir = "internal/languages/testdata/guard"

// The guard tells a language from any other receiver, both ways, on the Go files of testdata/guard read as a tree of their own: another
// type's As and T are no messages, under any name and in a file that imports the library too, and a language's message is one through a
// call, a field, an embedding, an interface, a type parameter, a method expression, a function of another package, the dot and a
// renamed import, in a file of another platform, of a build tag, of ignore, and with English that is not constant. Each line marked
// "// want" yields what the mark names, and no other line yields anything. Fails naming each line that yields other than it is marked
func TestGuardTellsALanguage(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	tr, err := readAt(root, guardDir, []domain{{Folder: guardDir, Domain: "guard"}})
	if err != nil {
		t.Fatalf("testdata could not be read as a tree: %v", err)
	}
	for _, unread := range tr.unread {
		t.Errorf("%s: this file of testdata does not parse", unread)
	}
	got := map[string][]string{}
	for _, text := range tr.texts {
		got[text.at] = append(got[text.at], "message "+strconv.Quote(text.key))
	}
	for kind, findings := range map[string][]finding{"loose": tr.loose, "untyped": tr.untyped, "outside": tr.outside} {
		for _, f := range findings {
			got[f.at()] = append(got[f.at()], kind)
		}
	}
	want, err := marked(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) == 0 {
		t.Fatalf("%s marks nothing, so it proves nothing", guardDir)
	}
	places := map[string]bool{}
	for place := range got {
		places[place] = true
	}
	for place := range want {
		places[place] = true
	}
	for _, place := range slices.Sorted(maps.Keys(places)) {
		yields, marks := got[place], want[place]
		slices.Sort(yields)
		slices.Sort(marks)
		if !slices.Equal(yields, marks) {
			t.Errorf("%s yields %q, and is marked %q", place, yields, marks)
		}
	}
}

// What each line of testdata/guard is marked to yield, by file:line below the root
func marked(root string) (map[string][]string, error) {
	out := map[string][]string{}
	err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(guardDir)), func(at string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(at, ".go") {
			return err
		}
		data, err := os.ReadFile(at)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, at)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		for i, line := range strings.Split(string(data), "\n") {
			_, mark, ok := strings.Cut(line, "// want ")
			if !ok {
				continue
			}
			yields, err := marks(mark)
			if err != nil {
				return fmt.Errorf("%s:%d: %v", rel, i+1, err)
			}
			place := rel + ":" + strconv.Itoa(i+1)
			out[place] = append(out[place], yields...)
		}
		return nil
	})
	return out, err
}

// What one mark names, its parts apart by semicolons: message, plural and context with the English and context they are said with,
// loose, untyped and outside
func marks(mark string) ([]string, error) {
	var out, words []string
	flush := func() error {
		if len(words) == 0 {
			return nil
		}
		kind, args := words[0], words[1:]
		words = nil
		switch {
		case kind == "message" && len(args) == 1:
			out = append(out, "message "+strconv.Quote(lang.Key(args[0], "", "", false, false)))
		case kind == "plural" && len(args) == 2:
			out = append(out, "message "+strconv.Quote(lang.Key(args[1], args[0], "", true, false)))
		case kind == "context" && len(args) == 2:
			out = append(out, "message "+strconv.Quote(lang.Key(args[1], "", args[0], false, false)))
		case (kind == "loose" || kind == "untyped" || kind == "outside") && len(args) == 0:
			out = append(out, kind)
		default:
			return fmt.Errorf("%q is no mark", strings.Join(append([]string{kind}, args...), " "))
		}
		return nil
	}
	for rest := strings.TrimSpace(mark); rest != ""; rest = strings.TrimLeft(rest, " ") {
		switch {
		case rest[0] == ';':
			if err := flush(); err != nil {
				return nil, err
			}
			rest = rest[1:]
		case rest[0] == '"':
			quoted, err := strconv.QuotedPrefix(rest)
			if err != nil {
				return nil, err
			}
			text, err := strconv.Unquote(quoted)
			if err != nil {
				return nil, err
			}
			words = append(words, text)
			rest = rest[len(quoted):]
		default:
			end := strings.IndexAny(rest, " ;")
			if end < 0 {
				end = len(rest)
			}
			words = append(words, rest[:end])
			rest = rest[end:]
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}
