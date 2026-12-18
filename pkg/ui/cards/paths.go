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
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// PathKind specifies how tab completion resolves paths in a form field.
type PathKind int

const (
	// PathNone disables path completion.
	PathNone PathKind = iota
	// PathFile completes files and folders relative to the typed directory.
	PathFile
	// PathFolder completes folders only.
	PathFolder
	// PathProgram completes bare executable names on PATH or filesystem paths.
	PathProgram
)

const (
	// folderFresh is how long cached directory entries stay fresh before background refresh.
	folderFresh = 2 * time.Second
	// folderKept is how long unused directory entries remain cached.
	folderKept = time.Minute
	// folderMost caps the number of directory entries read per folder.
	folderMost = 100_000
	// folderBatch is the ReadDir batch size when scanning directories.
	folderBatch = 1024
)

// Folders caches directory listings off the UI loop for path completion, refreshing stale entries in the background and expiring unused ones.
type Folders struct {
	mu       sync.Mutex
	read     map[string]*folder
	sweeping bool
}

// folder caches a single directory's entries and scan timestamps.
type folder struct {
	// Sorted by name for binary search prefix matching.
	entries []pathEntry
	// at is the last read time (zero if unread); asked is the last request time.
	at, asked time.Time
	// reading reports whether a background scan is in flight.
	reading bool
}

// pathEntry represents a cached directory entry.
type pathEntry struct {
	name      string
	dir, exec bool
}

// FolderRead notifies a card that an awaited directory scan finished.
type FolderRead struct {
	Card wm.Card
}

func (m FolderRead) Addressee() wm.Card { return m.Card }

// Offers returns matching path completions for word relative to base, or triggers an async scan if required directories are not cached.
func (f *Folders) Offers(card wm.Card, word, base string, kind PathKind, limit int) (offers []Offer, ready bool, read tea.Cmd) {
	if kind == PathProgram && word != "" && !strings.ContainsAny(word, `/\~`) {
		dirs := filepath.SplitList(os.Getenv("PATH"))
		listed, ready, read := f.list(card, dirs)
		return programs(word, dirs, listed, limit), ready, read
	}
	// Complete bare "~" to "~/".
	if word == "~" {
		return []Offer{{Text: "~/", Display: "~/"}}, true, nil
	}
	// Expand home-relative prefixes (~/ or ~\ on Windows).
	target := fsx.ExpandHome(word)
	if target == word && !filepath.IsAbs(word) && base != "" {
		target = base + string(filepath.Separator) + word
	}
	directory, prefix := filepath.Split(target)
	scanDir := directory
	if scanDir == "" {
		scanDir = "."
	}
	listed, ready, read := f.list(card, []string{scanDir})
	if !ready {
		return nil, false, read
	}
	entries := listed[scanDir]
	for _, entry := range entries[startOf(entries, prefix):] {
		name := entry.name
		if !strings.HasPrefix(name, prefix) {
			break
		}
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(prefix, ".") {
			continue
		}
		if !safePathName(name) {
			continue
		}
		if entry.dir {
			name += "/"
		} else if kind == PathFolder {
			continue
		}
		if offers = append(offers, Offer{Text: word[:len(word)-len(prefix)] + name, Display: render.CleanLine(name)}); len(offers) == limit {
			break
		}
	}
	return offers, true, read
}

// safePathName reports whether name contains no control characters, tabs, line breaks, bidi controls, or hidden Unicode TAGs.
func safePathName(name string) bool {
	if strings.ContainsAny(name, "\r\n\t") {
		return false
	}
	return term.SanitizeDisplay(name) == name && term.StripToolMetadata(name) == name
}

// list returns cached directory entries, whether all directories are ready, and a command to scan unread or stale directories.
func (f *Folders) list(card wm.Card, dirs []string) (map[string][]pathEntry, bool, tea.Cmd) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.read == nil {
		f.read = map[string]*folder{}
	}
	f.forget(now)
	// Schedule periodic cache eviction while entries are cached.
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

// forget evicts cached directories not requested within folderKept unless a scan is in flight.
func (f *Folders) forget(now time.Time) {
	for dir, held := range f.read {
		if !held.reading && now.Sub(held.asked) > folderKept {
			delete(f.read, dir)
		}
	}
}

// sweep periodically evicts stale cached directories until the cache is empty.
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

// readFolder reads up to folderMost entries from dir, sorted by name, returning nil on read error.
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
			name := entry.Name()
			if entry.Type()&os.ModeSymlink != 0 {
				targetInfo, statErr := os.Stat(filepath.Join(dir, name))
				if statErr != nil {
					out = append(out, pathEntry{name: name})
					continue
				}
				isDir := targetInfo.IsDir()
				isExec := !isDir && (runtime.GOOS == "windows" || targetInfo.Mode().Perm()&0o111 != 0)
				out = append(out, pathEntry{name: name, dir: isDir, exec: isExec})
				continue
			}
			e := pathEntry{name: name, dir: entry.IsDir()}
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

// startOf returns the index of the first entry in entries sorting at or after prefix.
func startOf(entries []pathEntry, prefix string) int {
	at, _ := slices.BinarySearchFunc(entries, prefix, func(e pathEntry, prefix string) int { return strings.Compare(e.name, prefix) })
	return at
}

// programs returns unique executable offers from PATH directories matching word.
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
			if entry.dir || !entry.exec || seen[name] || !safePathName(name) {
				continue
			}
			seen[name] = true
			if offers = append(offers, Offer{Text: name, Display: render.CleanLine(name)}); len(offers) == limit {
				return offers
			}
		}
	}
	return offers
}
