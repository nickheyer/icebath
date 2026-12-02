package references

import (
	"cmp"
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/references"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long the files of a folder as completion listed them are taken as they stand
const listingKept = 5 * time.Second

// Paths after @file: the entries of the folder the typed path names whose names start as its last part does, folders ending with a slash
// so taking one lists it next
func (b *builtin) files(_ context.Context, ask references.Ask, typed string, limit int) []references.Offer {
	return entries(ask, "file", typed, limit, false)
}

// Paths after @folder: the folders of the folder the typed path names whose names start as its last part does
func (b *builtin) folders(_ context.Context, ask references.Ask, typed string, limit int) []references.Offer {
	return entries(ask, "folder", typed, limit, true)
}

// One entry of the folder a typed path names, as completion offers it
type Entry struct {
	// The path as it was typed up to the entry's folder, then its name, a folder's ending with the separator so taking it lists it next
	Path   string
	Name   string
	Folder bool
	Size   int64
}

// Entries of the folder a typed path names whose names start as its last part does, at most limit, folders first then by name: from the
// folder given, from the home with ~, or whole. Hidden entries and the folders broad scans skip are listed once their name is begun; only
// folders when asked
func Entries(folder, typed string, limit int, folders bool) []Entry {
	dir, part := filepath.Split(typed)
	search := fsx.ExpandHome(dir)
	if !filepath.IsAbs(search) {
		if folder == "" {
			return nil
		}
		search = filepath.Join(folder, search)
	}
	listed, err := os.ReadDir(search)
	if err != nil {
		return nil
	}
	var found []Entry
	lower := strings.ToLower(part)
	for _, item := range listed {
		name := item.Name()
		if !strings.HasPrefix(strings.ToLower(name), lower) {
			continue
		}
		info, err := os.Stat(filepath.Join(search, name))
		if err != nil {
			continue
		}
		if part == "" && (strings.HasPrefix(name, ".") || info.IsDir() && tools.Skipped(name)) {
			continue
		}
		if folders && !info.IsDir() {
			continue
		}
		found = append(found, Entry{Path: dir + name, Name: name, Folder: info.IsDir(), Size: info.Size()})
	}
	slices.SortFunc(found, func(a, b Entry) int {
		if a.Folder != b.Folder {
			if a.Folder {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	found = found[:min(len(found), limit)]
	for i := range found {
		if found[i].Folder {
			found[i].Path += string(filepath.Separator)
		}
	}
	return found
}

// Entries of the folder a typed path names as offers after the prefix, in the style it was typed: from the session's folder, from the home
// with ~, or whole; quoted as it was, or once a name holds a space
func entries(ask references.Ask, prefix, typed string, limit int, folders bool) []references.Offer {
	quote := ""
	if typed != "" && strings.IndexByte("`\"'", typed[0]) >= 0 {
		quote, typed = typed[:1], typed[1:]
	}
	var out []references.Offer
	for _, one := range Entries(ask.Folder, typed, limit, folders) {
		named := one.Path
		offer := references.Offer{Display: one.Name, Meta: strs.Size(float64(one.Size))}
		if one.Folder {
			offer.Display, offer.Meta = one.Name+"/", "folder"
		}
		mark := quote
		if mark == "" && strings.ContainsAny(named, " \t") {
			mark = `"`
			if strings.Contains(named, `"`) {
				mark = "`"
			}
		}
		closing := mark
		if one.Folder {
			// A folder stays open in its quotes, so what is typed next goes on inside them
			closing = ""
		}
		offer.Text = "@" + prefix + ":" + mark + named + closing
		out = append(out, offer)
	}
	return out
}

// Files and folders of the session's folder a word typed after an @ with no prefix matches by name: the name itself, its start, a part of
// it, a part of the path, then its letters in order; files offered as @file and folders as @folder
func (b *builtin) matches(ctx context.Context, ask references.Ask, typed string, limit int) []references.Offer {
	if ask.Folder == "" {
		return nil
	}
	type hit struct {
		path   string
		folder bool
		score  int
	}
	var hits []hit
	seen := map[string]bool{}
	consider := func(rel string, folder bool) {
		if seen[rel] {
			return
		}
		seen[rel] = true
		if hidden(rel) && !strings.HasPrefix(typed, ".") {
			return
		}
		if score := scored(rel, typed); score > 0 {
			hits = append(hits, hit{path: rel, folder: folder, score: score})
		}
	}
	for _, file := range b.project(ctx, ask.Folder) {
		consider(file, false)
		for parent := path.Dir(file); parent != "." && parent != "/"; parent = path.Dir(parent) {
			consider(parent, true)
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(len(a.path), len(b.path)), strings.Compare(a.path, b.path))
	})
	var out []references.Offer
	for _, one := range hits[:min(len(hits), limit)] {
		where := path.Dir(one.path)
		if where == "." {
			where = ""
		}
		if one.folder {
			out = append(out, references.Offer{Text: "@folder:" + written(one.path+"/"), Display: path.Base(one.path) + "/", Meta: where})
			continue
		}
		out = append(out, references.Offer{Text: "@file:" + written(one.path), Display: path.Base(one.path), Meta: where})
	}
	return out
}

// Whether a slash separated path has a hidden part
func hidden(rel string) bool {
	return slices.ContainsFunc(strings.Split(rel, "/"), func(part string) bool { return strings.HasPrefix(part, ".") })
}

// How well a path matches a word, higher better and 0 for no match: its name the word, starting with it, holding it, the path holding it,
// then the word's letters in order in the name, more so where they start its parts
func scored(rel, word string) int {
	if word == "" {
		return 1
	}
	name := strings.ToLower(path.Base(rel))
	query := strings.ToLower(word)
	switch {
	case name == query:
		return 100
	case strings.HasPrefix(name, query):
		return 80
	case strings.Contains(name, query):
		return 60
	case strings.Contains(strings.ToLower(rel), query):
		return 40
	}
	letters := []rune(query)
	at, starts := 0, 0
	previous := '_'
	for _, r := range name {
		if at < len(letters) && r == letters[at] {
			if strings.ContainsRune("_-./", previous) {
				starts++
			}
			at++
		}
		previous = r
	}
	switch {
	case at < len(letters):
		return 0
	case float64(starts) >= float64(len(letters))*0.5:
		return 35
	}
	return 25
}

// Files of the folder as completion lists them, looked at again once the last look is older than a few seconds
func (b *builtin) project(ctx context.Context, folder string) []string {
	b.mu.Lock()
	kept, ok := b.listed[folder]
	b.mu.Unlock()
	if ok && time.Since(kept.at) < listingKept {
		return kept.files
	}
	files := listFiles(ctx, folder, scanned)
	b.mu.Lock()
	defer b.mu.Unlock()
	for name, old := range b.listed {
		if time.Since(old.at) >= listingKept {
			delete(b.listed, name)
		}
	}
	b.listed[folder] = listing{files: files, at: time.Now()}
	return files
}
