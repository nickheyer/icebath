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

// What was read of the skill folders and files on disk, each kept with what it was read from and read again once that moved. The whole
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

// The records of a usage file as one read of it found, with the version of the file taken before it was read
type usageFile struct {
	version string
	records map[string]Record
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

// Drops what is kept under the key, so a file this code just wrote is read again. A read of any kind that began before is not kept
func drop[K comparable, V any](d *disk, m *map[K]V, key K) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.generation++
	delete(*m, key)
}

// What a skill file holds, as one read of it found
type skillFile struct {
	version string
	// Whether its bytes are UTF-8 through and through, a byte order mark aside
	strict bool
	// Its frontmatter and the first line of its body that is no heading, read with bytes that are not UTF-8 replaced
	fm    Frontmatter
	first string
	// Name a quick read of its start finds, none when it declares none
	name string
}

// What the skill file at the path holds, read again only once its version moved, and on each read while it changed a moment ago; false
// when it can't be read
func readSkill(file string) (skillFile, bool) {
	current, settled := fsx.Settled(file)
	known, ok, generation := recall(kept, &kept.files, file)
	if ok && settled && current != "" && known.version == current {
		return known, true
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return skillFile{}, false
	}
	content := decodeText(data)
	fm, body := Parse(content)
	_, invalid := strictText(data, file)
	out := skillFile{version: current, strict: invalid == nil, fm: fm, first: firstLine(body), name: nameIn(content, "")}
	if settled && current != "" {
		keep(kept, &kept.files, generation, file, out)
	}
	return out, true
}

// One walk of a folder for its skills: each folder it read with its version, each link it looked through, the SKILL.md files it found, and
// whether every folder was settled as it was read
type folderWalk struct {
	at      time.Time
	folders []folderTime
	links   []linkKind
	files   []string
	settled bool
}

// A folder a walk read: its version, taken before it was read, and whether it was a folder at all
type folderTime struct {
	path    string
	version string
	there   bool
}

// A link a walk met, and whether it led to a folder
type linkKind struct {
	path string
	dir  bool
}

// Whether every folder of the walk holds the same entries as when it was read, which moves the folder's version, and every link leads
// where it led, so walking again finds the same files. A walk made while a folder changed a moment ago, or as old as a catalog is ever
// trusted, is walked again
func (w folderWalk) holds(now time.Time) bool {
	if !w.settled || now.Sub(w.at) >= catalogTTL {
		return false
	}
	for _, f := range w.folders {
		there := fsx.IsDir(f.path)
		if there != f.there {
			return false
		}
		if version, settled := fsx.Settled(f.path); there && (!settled || version != f.version) {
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

// Digests of a folder on disk, with the fingerprint they were read under. Each empty until asked for
type folderDigest struct {
	fingerprint    string
	plain, runtime string
}

// Every path of a folder on disk with its kind and version, in one walk as a digest of it walks it, a link looked through as a digest reads
// it: what the digest is read again for once it moves. And whether every path is settled
func fingerprint(dir string) (string, bool) {
	var b strings.Builder
	all := true
	fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			b.WriteString(p + "\x00!\x01")
			return nil
		}
		version, settled := fsx.Settled(filepath.Join(dir, filepath.FromSlash(p)))
		all = all && settled
		if version == "" {
			b.WriteString(p + "\x00?\x01")
			return nil
		}
		fmt.Fprintf(&b, "%s\x00%d\x00%s\x01", p, d.Type(), version)
		return nil
	})
	return b.String(), all
}

// Digest of a folder on disk as treeHash reads it, under the fingerprint taken of it just before: kept, and read again only once the
// fingerprint moved. One a file could not be read for, or read while a file of the folder changed a moment ago, is never kept
func digestUnder(dir, mark string, settled, runtime bool) string {
	known, ok, generation := recall(kept, &kept.digests, dir)
	if !ok || !settled || known.fingerprint != mark {
		known = folderDigest{fingerprint: mark}
	}
	if runtime && known.runtime != "" {
		return known.runtime
	}
	if !runtime && known.plain != "" {
		return known.plain
	}
	digest, whole := treeDigest(os.DirFS(dir), ".", runtime)
	if !whole || !settled {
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
	version string
	text    string
}

// What the DESCRIPTION.md at the path says its category holds, in one line. Empty when it says nothing or can't be read. Read again only
// once its version moved, and on each read while it changed a moment ago
func describedIn(file string) string {
	current, settled := fsx.Settled(file)
	known, ok, generation := recall(kept, &kept.abouts, file)
	if ok && settled && current != "" && known.version == current {
		return known.text
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	fm, _ := Parse(string(data))
	text := strs.Line(str(fm["description"]))
	if settled && current != "" {
		keep(kept, &kept.abouts, generation, file, about{version: current, text: text})
	}
	return text
}

// A bundle file as one read of it found: the bundle, whether it is a usable one, and why it can't be read
type bundleFile struct {
	version string
	bundle  Bundle
	ok      bool
	err     error
}

// A skill of a source's tree: its declared name and its folder, in the tree's path order
type treeSkill struct {
	name, dir string
}

// Every skill of a tree in path order, excluded folders and the support folders of skills left out, each by the name its SKILL.md
// declares, otherwise its folder's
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

// Skills of a source's tree in path order: read once for a tree in the binary, which never changes, and for a folder again only once the
// fingerprint of the folder on disk moved, which holds every file of the tree, and on each read while a file of it changed a moment ago
func treeSkillsOf(source Source) []treeSkill {
	if files, ok := source.Files.(*archive); ok {
		return files.skills()
	}
	if source.Dir == "" {
		return readTreeSkills(source.Files)
	}
	mark, settled := fingerprint(source.Dir)
	known, ok, generation := recall(kept, &kept.trees, source.Dir)
	if ok && settled && known.mark == mark {
		return known.skills
	}
	skills := readTreeSkills(source.Files)
	if settled {
		keep(kept, &kept.trees, generation, source.Dir, sourceTree{mark: mark, skills: skills})
	}
	return skills
}

// One look at the folders under some roots: each folder, its version and its child folders, and when it was taken
type look struct {
	at    time.Time
	parts []string
}

// Each folder under the roots with its version, its child folders and the versions of the files of its skills, as a catalog's change
// signature reads them: one look shared by every catalog checked against the same folders within a moment of it. Every file of a
// project's skill counts, as the scan that holds a dangerous one back reads them all
func lookAt(roots []root) []string {
	var dirs []string
	for _, r := range roots {
		dirs = append(dirs, fmt.Sprintf("%s\x01%d", r.dir, r.tier))
	}
	key := strings.Join(dirs, "\x00")
	now := time.Now()
	known, ok, generation := recall(kept, &kept.looks, key)
	if ok && now.Sub(known.at) < lookShared {
		return known.parts
	}
	var parts []string
	for _, r := range roots {
		signature(r.dir, &parts, signatureDepth, r.tier == TierProject)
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
	record := folderWalk{at: now, settled: true}
	walk(dir, map[string]bool{}, &record, func(folder string, files []string) {
		if slices.Contains(files, "SKILL.md") {
			record.files = append(record.files, filepath.Join(folder, "SKILL.md"))
		}
	})
	slices.Sort(record.files)
	if record.settled {
		keep(kept, &kept.walks, generation, dir, record)
	}
	return slices.Clone(record.files)
}

// A bundle file read, kept while its version stays and it is settled. One that can't be read at all is told each time and never kept
func readBundle(file string) (Bundle, bool, error) {
	current, settled := fsx.Settled(file)
	known, ok, generation := recall(kept, &kept.bundles, file)
	if settled && current != "" && ok && known.version == current {
		known.bundle.Skills = slices.Clone(known.bundle.Skills)
		return known.bundle, known.ok, known.err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		log.Warn().Str("path", file).AnErr("err", err).Msg("skills: could not read a bundle")
		return Bundle{}, false, nil
	}
	bundle, usable, err := parseBundle(data, file)
	if settled && current != "" {
		keep(kept, &kept.bundles, generation, file, bundleFile{version: current, bundle: bundle, ok: usable, err: err})
	}
	bundle.Skills = slices.Clone(bundle.Skills)
	return bundle, usable, err
}
