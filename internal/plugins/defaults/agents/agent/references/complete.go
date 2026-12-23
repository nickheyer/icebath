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

	"github.com/lotekrelay/icebath/v2/internal/references"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Duration a directory file-listing cache remains fresh.
const listingKept = 5 * time.Second

// Completes @file: paths matching the typed prefix, appending a trailing slash to directories.
func (b *builtin) files(ctx context.Context, ask references.Ask, typed string, limit int) []references.Offer {
	if b.boxedRepository(ask) {
		return b.boxedEntries(ctx, ask, "file", typed, limit, false)
	}
	return entries(ask, "file", typed, limit, false)
}

// Completes @folder: paths matching the typed prefix.
func (b *builtin) folders(ctx context.Context, ask references.Ask, typed string, limit int) []references.Offer {
	if b.boxedRepository(ask) {
		return b.boxedEntries(ctx, ask, "folder", typed, limit, true)
	}
	return entries(ask, "folder", typed, limit, true)
}

// Entry describes a directory entry offered during path completion.
type Entry struct {
	// Typed prefix plus entry name, with a trailing separator for directories.
	Path   string
	Name   string
	Folder bool
	Size   int64
}

// Entries lists up to limit entries under typed's directory matching its basename prefix, directories first. Hidden and skipped directories appear only once typed begins matching them.
func Entries(folder, typed string, limit int, folders bool) []Entry {
	if limit <= 0 {
		return nil
	}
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

// Formats directory entries as reference completion offers, quoting paths that contain spaces.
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
			// Keep directory quotes unclosed so the user can continue typing inside them.
			closing = ""
		}
		offer.Text = "@" + prefix + ":" + mark + named + closing
		out = append(out, offer)
	}
	return out
}

// Fuzzy-matches workspace files and directories for bare @ queries, returning @file and @folder offers.
func (b *builtin) matches(ctx context.Context, ask references.Ask, typed string, limit int) []references.Offer {
	if ask.Folder == "" || limit <= 0 {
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
	files := b.project(ctx, ask.Folder)
	if b.boxedRepository(ask) {
		files = b.boxedProject(ctx, ask)
	}
	for _, file := range files {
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
			out = append(out, references.Offer{Text: references.Written("@folder:", one.path+"/"), Display: path.Base(one.path) + "/",
				Meta: where})
			continue
		}
		out = append(out, references.Offer{Text: references.Written("@file:", one.path), Display: path.Base(one.path), Meta: where})
	}
	return out
}

// Reports whether any segment of a slash-separated path is hidden.
func hidden(rel string) bool {
	return slices.ContainsFunc(strings.Split(rel, "/"), func(part string) bool { return strings.HasPrefix(part, ".") })
}

// Scores how well rel matches word (0 = no match, higher = stronger match).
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

// Returns cached project file paths for folder, refreshing if older than listingKept.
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
