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

// Kind of path a field holds, which tab completes
type PathKind int

const (
	// No path: tab goes on to the next field
	PathNone PathKind = iota
	// A file, offered among the files and folders of the folder typed so far
	PathFile
	// A folder, offered among the folders alone
	PathFolder
	// A program: a bare name offered among the programs on PATH, anything else as a file
	PathProgram
)

const (
	// Time the entries of a folder read for completing a path are offered as they are, after which they are read again in the background
	folderFresh = 2 * time.Second
	// Time a folder no completion asked of is kept
	folderKept = time.Minute
	// Most entries of one folder read for completing paths, so a folder of millions of files neither takes long to read nor holds much: a
	// folder holding more is completed from the first of them the system lists
	folderMost = 100_000
	// Entries of a folder read at a time
	folderBatch = 1024
)

// Folders read off the UI loop for completing paths, one set to each place that completes them: the entries each folder had when it was
// read, offered at once, read again in the background once they are older than folderFresh, and let go of once no completion asked of them
// for folderKept, by a sweep that runs while any folder is held
type Folders struct {
	mu       sync.Mutex
	read     map[string]*folder
	sweeping bool
}

// One folder as it was read
type folder struct {
	// Entries sorted by name, so those a word starts are found by halving
	entries []pathEntry
	// When it was read, zero before it was, and when a completion last asked of it
	at, asked time.Time
	// A read of it is under way
	reading bool
}

// One entry of a folder: its name, whether it is a folder, and whether it is a program that may be run
type pathEntry struct {
	name      string
	dir, exec bool
}

// Sent to the card that completes once a folder it asked of was read, so a completion that waited on it completes again
type FolderRead struct {
	Card wm.Card
}

func (m FolderRead) Addressee() wm.Card { return m.Card }

// Completions of the path a word starts, as tab offers them, from the folders as they were read: the entries of its folder whose names
// start with what follows its last slash, hidden ones only once a dot is typed, folders ending in a slash, at most limit of them. A word
// starting ~/ is in the home folder, ~ alone is that folder, and any other that is not absolute is in base. A bare word for a program is
// offered the programs on PATH it starts. Ready is false while a folder the word needs was never read. The command reads what is not read
// yet or was read too long ago off the UI loop, then tells the card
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
	// A word in the home folder, ~/ or ~\ on Windows, is the one ExpandHome reads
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

// Entries of the folders as they were read, whether every one of them was, and the command that reads those never read or read too long
// ago, nil when none needs it
func (f *Folders) list(card wm.Card, dirs []string) (map[string][]pathEntry, bool, tea.Cmd) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.read == nil {
		f.read = map[string]*folder{}
	}
	f.forget(now)
	// The folders asked of now are let go of a while after the last ask, whether or not another completion comes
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

// readFolder returns a folder's entries sorted by name, at most folderMost of them, or nil when the folder can't be read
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

// Index of the first of the entries, sorted by name, whose name sorts at or after the prefix, where those the prefix starts begin
func startOf(entries []pathEntry, prefix string) int {
	at, _ := slices.BinarySearchFunc(entries, prefix, func(e pathEntry, prefix string) int { return strings.Compare(e.name, prefix) })
	return at
}

// Programs of the folders on PATH, in their order, whose names start with the word, each once, by name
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
