package skills

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most things each kind of reading of the skill folders keeps before it starts over
const keptMost = 4096

// How long one look at the skill folders answers every catalog checked against them, so the listings of one request and of windows that
// open together look once
const lookShared = time.Second

// What was read of the skill folders and files on disk, each kept with what it was read from and read again once that moved; the whole
// process shares it, and Forget drops all of it
var kept = &disk{}

type disk struct {
	mu sync.Mutex
	// Moves with every Forget, so a read that began before one is not kept after it
	generation uint64
	// Skill files, walks of skill folders, digests of skill folders, category descriptions and bundle files, by path
	files   map[string]skillFile
	walks   map[string]folderWalk
	digests map[string]folderDigest
	abouts  map[string]about
	bundles map[string]bundleFile
	// Skills of the trees of sources on disk, by folder
	trees map[string]sourceTree
	// Looks at skill folders the catalogs are checked against, by the folders looked at
	looks map[string]look
	// Records of skills' use, by the path of their file
	usage map[string]usageFile
}

// The records of a usage file as one read of it found, with the look at the file taken before it was read
type usageFile struct {
	info    fs.FileInfo
	records map[string]Record
}

// Whether two looks at a file found the same file as it was: its identity, size, time and mode
func sameFile(a, b fs.FileInfo) bool {
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && a.Mode() == b.Mode() && os.SameFile(a, b)
}

// A copy of each record kept, for a caller to change as it likes
func (u usageFile) copies() map[string]*Record {
	out := make(map[string]*Record, len(u.records))
	for name, record := range u.records {
		out[name] = &record
	}
	return out
}

// Drops everything read, so what is asked next is read again
func (d *disk) forget() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.generation++
	d.files, d.walks, d.digests, d.abouts, d.bundles, d.trees, d.looks, d.usage = nil, nil, nil, nil, nil, nil, nil, nil
}

// What is kept under the key, and the generation a read that replaces it begins in
func recall[K comparable, V any](d *disk, m *map[K]V, key K) (V, bool, uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	value, ok := (*m)[key]
	return value, ok, d.generation
}

// Keeps what was read under its key unless a Forget came since the read began, starting the kind over once it is full
func keep[K comparable, V any](d *disk, m *map[K]V, generation uint64, key K, value V) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.generation != generation {
		return
	}
	if *m == nil || len(*m) >= keptMost {
		*m = map[K]V{}
	}
	(*m)[key] = value
}

// Drops what is kept under the key, so a file this code just wrote is read again; a read of any kind that began before is not kept
func drop[K comparable, V any](d *disk, m *map[K]V, key K) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.generation++
	delete(*m, key)
}

// Size and time of a file as a look at it found them
type stamp struct {
	size int64
	mod  int64
}

func stampOf(info fs.FileInfo) stamp {
	return stamp{size: info.Size(), mod: info.ModTime().UnixNano()}
}

// What a skill file holds, as one read of it found
type skillFile struct {
	stamp
	// Whether its bytes are UTF-8 through and through, a byte order mark aside
	strict bool
	// Its frontmatter and the first line of its body that is no heading, read with bytes that are not UTF-8 replaced
	fm    Frontmatter
	first string
	// Name a quick read of its start finds, none when it declares none
	name string
}

// What the skill file at the path holds, read again only once its size or time moved; false when it can't be read
func readSkill(file string) (skillFile, bool) {
	info, err := os.Stat(file)
	if err != nil {
		return skillFile{}, false
	}
	current := stampOf(info)
	known, ok, generation := recall(kept, &kept.files, file)
	if ok && known.stamp == current {
		return known, true
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return skillFile{}, false
	}
	content := decodeText(data)
	fm, body := Parse(content)
	_, invalid := strictText(data, file)
	out := skillFile{stamp: current, strict: invalid == nil, fm: fm, first: firstLine(body), name: nameIn(content, "")}
	keep(kept, &kept.files, generation, file, out)
	return out, true
}

// One walk of a folder for its skills: each folder it read with its time, each link it looked through, and the SKILL.md files it found
type folderWalk struct {
	at      time.Time
	folders []folderTime
	links   []linkKind
	files   []string
}

// A folder a walk read: its time, taken before it was read, and whether it was a folder at all
type folderTime struct {
	path  string
	mod   int64
	there bool
}

// A link a walk met, and whether it led to a folder
type linkKind struct {
	path string
	dir  bool
}

// Whether every folder of the walk holds the same entries as when it was read, which moves the folder's time, and every link leads where
// it led, so walking again finds the same files. A walk as old as a catalog is ever trusted is walked again, which covers a change a coarse
// clock gave the time of the one before
func (w folderWalk) holds(now time.Time) bool {
	if now.Sub(w.at) >= catalogTTL {
		return false
	}
	for _, f := range w.folders {
		info, err := os.Stat(f.path)
		there := err == nil && info.IsDir()
		if there != f.there || there && info.ModTime().UnixNano() != f.mod {
			return false
		}
	}
	for _, l := range w.links {
		if fsx.IsDir(l.path) != l.dir {
			return false
		}
	}
	return true
}

// Digests of a folder on disk, with the fingerprint they were read under; each empty until asked for
type folderDigest struct {
	fingerprint    string
	plain, runtime string
}

// Every path of a tree with its kind, size and time, in one walk as a digest of it walks it, a link looked through as a digest reads it:
// what the digest is read again for once it moves
func fingerprint(tree fs.FS) string {
	var b strings.Builder
	fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			b.WriteString(p + "\x00!\x01")
			return nil
		}
		info, err := d.Info()
		if err == nil && d.Type()&fs.ModeSymlink != 0 {
			info, err = fs.Stat(tree, p)
		}
		if err != nil {
			b.WriteString(p + "\x00?\x01")
			return nil
		}
		fmt.Fprintf(&b, "%s\x00%d\x00%d\x00%d\x01", p, info.Mode(), info.Size(), info.ModTime().UnixNano())
		return nil
	})
	return b.String()
}

// Digest of a folder on disk as treeHash reads it, under the fingerprint taken of it just before: kept, and read again only once the
// fingerprint moved; one a file could not be read for is never kept
func digestUnder(dir, mark string, runtime bool) string {
	known, ok, generation := recall(kept, &kept.digests, dir)
	if !ok || known.fingerprint != mark {
		known = folderDigest{fingerprint: mark}
	}
	if runtime && known.runtime != "" {
		return known.runtime
	}
	if !runtime && known.plain != "" {
		return known.plain
	}
	digest, whole := treeDigest(os.DirFS(dir), ".", runtime)
	if !whole {
		return digest
	}
	if runtime {
		known.runtime = digest
	} else {
		known.plain = digest
	}
	keep(kept, &kept.digests, generation, dir, known)
	return digest
}

// What a category's DESCRIPTION.md says it holds, as one read of it found
type about struct {
	stamp
	text string
}

// What the DESCRIPTION.md at the path says its category holds, in one line; empty when it says nothing or can't be read. Read again only
// once its size or time moved
func describedIn(file string) string {
	info, err := os.Stat(file)
	if err != nil {
		return ""
	}
	current := stampOf(info)
	known, ok, generation := recall(kept, &kept.abouts, file)
	if ok && known.stamp == current {
		return known.text
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	fm, _ := Parse(string(data))
	text := strs.Line(str(fm["description"]))
	keep(kept, &kept.abouts, generation, file, about{stamp: current, text: text})
	return text
}

// A bundle file as one read of it found: the bundle, whether it is a usable one, and why it can't be read
type bundleFile struct {
	stamp
	bundle Bundle
	ok     bool
	err    error
}

// A skill of a source's tree: its declared name and its folder, in the tree's path order
type treeSkill struct {
	name, dir string
}

// Every skill of a tree in path order, excluded folders and the support folders of skills left out, each by the name its SKILL.md
// declares, else its folder's
func readTreeSkills(tree fs.FS) []treeSkill {
	var out []treeSkill
	for _, p := range treePaths(tree, ".") {
		if path.Base(p) != "SKILL.md" || treeExcluded(tree, p) {
			continue
		}
		dir := path.Dir(p)
		name := path.Base(dir)
		if data, err := fs.ReadFile(tree, p); err == nil {
			name = nameIn(decodeText(data), name)
		}
		out = append(out, treeSkill{name: name, dir: dir})
	}
	return out
}

// The skills of a source's tree read from a folder, with the fingerprint of the folder they were read under
type sourceTree struct {
	mark   string
	skills []treeSkill
}

// Skills of a source's tree in path order: read once for a tree in the binary, which never changes, and for a folder again only once its
// fingerprint moved
func treeSkillsOf(source Source) []treeSkill {
	if files, ok := source.Files.(*archive); ok {
		return files.skills()
	}
	if source.Dir == "" {
		return readTreeSkills(source.Files)
	}
	mark := fingerprint(source.Files)
	known, ok, generation := recall(kept, &kept.trees, source.Dir)
	if ok && known.mark == mark {
		return known.skills
	}
	skills := readTreeSkills(source.Files)
	keep(kept, &kept.trees, generation, source.Dir, sourceTree{mark: mark, skills: skills})
	return skills
}

// One look at the folders under some roots: each folder, its time and its child folders, and when it was taken
type look struct {
	at    time.Time
	parts []string
}

// Each folder under the roots with its time and its child folders, as a catalog's change signature reads them: one look shared by every
// catalog checked against the same folders within a moment of it
func lookAt(roots []root) []string {
	var dirs []string
	for _, r := range roots {
		dirs = append(dirs, r.dir)
	}
	key := strings.Join(dirs, "\x00")
	now := time.Now()
	known, ok, generation := recall(kept, &kept.looks, key)
	if ok && now.Sub(known.at) < lookShared {
		return known.parts
	}
	var parts []string
	for _, r := range roots {
		signature(r.dir, &parts, signatureDepth)
	}
	keep(kept, &kept.looks, generation, key, look{at: now, parts: parts})
	return parts
}

// Sorted SKILL.md paths under a folder, symlinked folders followed, excluded folders and the support folders of skills skipped: walked
// again only once a folder of the last walk changed its entries or a link of it leads elsewhere
func skillFiles(dir string) []string {
	now := time.Now()
	known, ok, generation := recall(kept, &kept.walks, dir)
	if ok && known.holds(now) {
		return slices.Clone(known.files)
	}
	record := folderWalk{at: now}
	walk(dir, map[string]bool{}, &record, func(folder string, files []string) {
		if slices.Contains(files, "SKILL.md") {
			record.files = append(record.files, filepath.Join(folder, "SKILL.md"))
		}
	})
	slices.Sort(record.files)
	keep(kept, &kept.walks, generation, dir, record)
	return slices.Clone(record.files)
}

// A bundle file read, kept while its size and time stay; one that can't be read at all is told each time and never kept
func readBundle(file string) (Bundle, bool, error) {
	info, statErr := os.Stat(file)
	known, ok, generation := recall(kept, &kept.bundles, file)
	if statErr == nil && ok && known.stamp == stampOf(info) {
		known.bundle.Skills = slices.Clone(known.bundle.Skills)
		return known.bundle, known.ok, known.err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		log.Warn().Str("path", file).AnErr("err", err).Msg("skills: could not read a bundle")
		return Bundle{}, false, nil
	}
	bundle, usable, err := parseBundle(data, file)
	if statErr == nil {
		keep(kept, &kept.bundles, generation, file, bundleFile{stamp: stampOf(info), bundle: bundle, ok: usable, err: err})
	}
	bundle.Skills = slices.Clone(bundle.Skills)
	return bundle, usable, err
}
