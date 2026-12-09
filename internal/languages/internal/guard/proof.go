package guard

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Proves the guard on the Go files in a testdata folder below the root, read with the facts as a separate tree with the folder as its only
// domain. Each line with a "// want" mark yields exactly the mark's yields, and every other line yields nothing. Returns a report for
// each line that yields something else
func Proof(root, folder string, facts Facts) ([]string, error) {
	facts.Domains = []Domain{{Folder: folder, Domain: "guard"}}
	tr, err := Read(root, folder, facts, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("the testdata could not be read as a tree: %w", err)
	}
	var out []string
	for _, unread := range tr.Unread {
		out = append(out, unread+": this testdata file does not parse")
	}
	got := map[string][]string{}
	for _, text := range tr.Texts {
		got[text.At] = append(got[text.At], "message "+strconv.Quote(text.Key))
	}
	for kind, findings := range map[string][]Finding{"loose": tr.Loose, "untyped": tr.Untyped, "outside": tr.Outside} {
		for _, f := range findings {
			got[f.At()] = append(got[f.At()], kind)
		}
	}
	want, err := marked(root, folder)
	if err != nil {
		return nil, err
	}
	if len(want) == 0 {
		return nil, fmt.Errorf("%s has no marks, so it proves nothing", folder)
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
			out = append(out, fmt.Sprintf("%s yields %q, and its mark wants %q", place, yields, marks))
		}
	}
	return out, nil
}

// The yields each marked line in a testdata folder wants, by file:line below the root
func marked(root, folder string) (map[string][]string, error) {
	out := map[string][]string{}
	err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(folder)), func(at string, entry fs.DirEntry, err error) error {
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

// The yields one mark wants, its parts apart by semicolons: message, plural and context with their English and context words, and
// loose, untyped and outside alone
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
			return fmt.Errorf("%q is not a mark", strings.Join(append([]string{kind}, args...), " "))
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
