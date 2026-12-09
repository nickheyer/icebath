package cards

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// PathKind is the kind of path in a field, which tab completes
type PathKind int

const (
	// No path: tab goes on to the next field
	PathNone PathKind = iota
	// A file, offered among the files and folders in the folder typed so far
	PathFile
	// A folder, offered only among folders
	PathFolder
	// A program: a bare name offered among the programs on PATH, anything else as a file
	PathProgram
)

const (
	// folderFresh is how long the entries read from a folder for path completion are offered unchanged. After that, the entries are read
	// again in the background
	folderFresh = 2 * time.Second
	// folderKept is how long a folder stays kept after the last completion request for it
	folderKept = time.Minute
	// folderMost is the maximum number of entries read from one folder for path completion, so a folder with millions of files neither takes
	// long to read nor uses much memory. A folder with more entries is completed from the first entries that the system lists
	folderMost = 100_000
	// folderBatch is the number of folder entries read at a time
	folderBatch = 1024
)

// Folders keeps the folders read off the UI loop for path completion, one set for each place that completes paths. It offers the entries
// that each folder had at its last read at once, reads them again in the background once they are older than folderFresh, and releases a
// folder when no completion requested it for folderKept, through a sweep that runs while any folder is kept
type Folders struct {
	mu       sync.Mutex
	read     map[string]*folder
	sweeping bool
}

// folder is one folder from its last read
type folder struct {
	// Entries sorted by name, so those a word starts are found by halving
	entries []pathEntry
	// at is the time of the last read, or zero before the first read, and asked is the time of the last completion request
	at, asked time.Time
	// reading reports whether the folder is being read
	reading bool
}

// pathEntry is one folder entry: its name, whether it is a folder, and whether it is a program that may be run
type pathEntry struct {
	name      string
	dir, exec bool
}

// FolderRead goes to the card that completes paths after its requested folder was read, so a completion that waited on the folder
// completes again
type FolderRead struct {
	Card wm.Card
}

func (m FolderRead) Addressee() wm.Card { return m.Card }

// Offers returns the tab completions for the path that a word starts, from the folders at their last read: the entries in the word's
// folder with names that start with the text after its last slash, hidden entries only once a dot is typed, and folders with a trailing
// slash, up to limit entries. A word that starts with ~/ is in the home folder, a lone ~ is the home folder, and any other relative word is
// in base. A bare word for a program gets the programs on PATH that it starts. ready is false while the word needs a folder that was never
// read. The read command reads unread or stale folders off the UI loop, then notifies the card
func (f *Folders) Offers(card wm.Card, word, base string, kind PathKind, limit int) (offers []Offer, ready bool, read tea.Cmd) {
	if kind == PathProgram && word != "" && !strings.ContainsAny(word, `/\~`) {
		dirs := filepath.SplitList(os.Getenv("PATH"))
		listed, ready, read := f.list(card, dirs)
		return programs(word, dirs, listed, limit), ready, read
	}
	// The home folder typed as ~ alone is completed to the folder it stands for
	if word == "~" {
		return []Offer{{Text: "~/", Display: "~/"}}, true, nil
	}
	// A word in the home folder, ~/ or ~\ on Windows, is a word that ExpandHome expands
	target := fsx.ExpandHome(word)
	if target == word && !filepath.IsAbs(word) {
		target = base + string(filepath.Separator) + word
	}
	directory, prefix := filepath.Split(target)
	listed, ready, read := f.list(card, []string{directory})
	if !ready {
		return nil, false, read
	}
	entries := listed[directory]
	for _, entry := range entries[startOf(entries, prefix):] {
		name := entry.name
		if !strings.HasPrefix(name, prefix) {
			break
		}
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(prefix, ".") {
			continue
		}
		if entry.dir {
			name += "/"
		} else if kind == PathFolder {
			continue
		}
		if offers = append(offers, Offer{Text: word[:len(word)-len(prefix)] + name, Display: name}); len(offers) == limit {
			break
		}
	}
	return offers, true, read
}

// list returns the folder entries from the last reads, whether every folder was read, and the command that reads the folders that are
// unread or stale, or nil when no folder needs a read
func (f *Folders) list(card wm.Card, dirs []string) (map[string][]pathEntry, bool, tea.Cmd) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.read == nil {
		f.read = map[string]*folder{}
	}
	f.forget(now)
	// The sweep releases the folders requested now a while after the last request, whether or not another completion comes
	if !f.sweeping {
		f.sweeping = true
		time.AfterFunc(folderKept, f.sweep)
	}
	listed := map[string][]pathEntry{}
	ready := true
	var due []string
	for _, dir := range dirs {
		held, ok := f.read[dir]
		if !ok {
			held = &folder{}
			f.read[dir] = held
		}
		held.asked = now
		if held.at.IsZero() {
			ready = false
		} else {
			listed[dir] = held.entries
		}
		if !held.reading && (held.at.IsZero() || now.Sub(held.at) > folderFresh) {
			held.reading = true
			due = append(due, dir)
		}
	}
	if len(due) == 0 {
		return listed, ready, nil
	}
	return listed, ready, func() tea.Msg {
		for _, dir := range due {
			entries := readFolder(dir)
			f.mu.Lock()
			held, ok := f.read[dir]
			if !ok {
				held = &folder{asked: time.Now()}
				f.read[dir] = held
			}
			held.entries, held.at, held.reading = entries, time.Now(), false
			f.mu.Unlock()
		}
		return FolderRead{Card: card}
	}
}

// forget removes the folders that completions have not requested within folderKept, but keeps a folder that is still being read until its
// read ends
func (f *Folders) forget(now time.Time) {
	for dir, held := range f.read {
		if !held.reading && now.Sub(held.asked) > folderKept {
			delete(f.read, dir)
		}
	}
}

// sweep removes the folders that completions have not requested recently. It repeats while any folder is kept and stops when the list is
// empty
func (f *Folders) sweep() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forget(time.Now())
	if len(f.read) == 0 {
		f.sweeping = false
		return
	}
	time.AfterFunc(folderKept, f.sweep)
}

// readFolder returns up to folderMost folder entries sorted by name, or nil when the folder can't be read
func readFolder(dir string) []pathEntry {
	d, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer d.Close()
	var out []pathEntry
	for len(out) < folderMost {
		entries, err := d.ReadDir(min(folderBatch, folderMost-len(out)))
		for _, entry := range entries {
			e := pathEntry{name: entry.Name(), dir: entry.IsDir()}
			if !e.dir {
				info, err := entry.Info()
				e.exec = err == nil && (runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0)
			}
			out = append(out, e)
		}
		if err != nil {
			break
		}
	}
	slices.SortFunc(out, func(a, b pathEntry) int { return strings.Compare(a.name, b.name) })
	return out
}

// startOf returns the index of the first entry, in entries sorted by name, with a name that sorts at or after prefix. The entries with
// names that start with prefix begin there
func startOf(entries []pathEntry, prefix string) int {
	at, _ := slices.BinarySearchFunc(entries, prefix, func(e pathEntry, prefix string) int { return strings.Compare(e.name, prefix) })
	return at
}

// programs returns the programs in the PATH folders, in PATH order, with names that start with word, each name once
func programs(word string, dirs []string, listed map[string][]pathEntry, limit int) []Offer {
	var offers []Offer
	seen := map[string]bool{}
	for _, dir := range dirs {
		entries := listed[dir]
		for _, entry := range entries[startOf(entries, word):] {
			name := entry.name
			if !strings.HasPrefix(name, word) {
				break
			}
			if entry.dir || !entry.exec || seen[name] {
				continue
			}
			seen[name] = true
			if offers = append(offers, Offer{Text: name, Display: name}); len(offers) == limit {
				return offers
			}
		}
	}
	return offers
}
