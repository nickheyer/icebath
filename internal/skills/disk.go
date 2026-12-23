package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// keptMost caps cached entries per category in the shared disk cache.
const keptMost = 4096

// kept is the process-wide disk cache of parsed skills, directory walks, digests, and usage records.
var kept = &disk{}

type disk struct {
	mu sync.Mutex
	// Incremented on Forget or drop to prevent stale in-flight reads from being cached.
	generation uint64
	// Cached skill files, directory walks, directory digests, category descriptions, and bundle files by path.
	files   map[string]skillFile
	walks   map[string]folderWalk
	digests map[string]folderDigest
	abouts  map[string]about
	bundles map[string]bundleFile
	// Cached skill lists from on-disk source trees, keyed by directory.
	trees map[string]sourceTree
	// Cached usage records by file path.
	usage map[string]usageFile
}

// usageFile caches parsed usage records along with the file version stamp.
type usageFile struct {
	version string
	records map[string]Record
}

// copies returns deep copies of cached records, including their folder lists, so callers can mutate them safely.
func (u usageFile) copies() map[string]*Record {
	out := make(map[string]*Record, len(u.records))
	for name, record := range u.records {
		record.Holds = slices.Clone(record.Holds)
		out[name] = &record
	}
	return out
}

// forget clears all cached entries and increments generation.
func (d *disk) forget() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.generation++
	d.files, d.walks, d.digests, d.abouts, d.bundles, d.trees, d.usage = nil, nil, nil, nil, nil, nil, nil
}

// recall fetches a cached entry and returns the current cache generation.
func recall[K comparable, V any](d *disk, m *map[K]V, key K) (V, bool, uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	value, ok := (*m)[key]
	return value, ok, d.generation
}

// keep stores value under key if generation still matches, resetting the map at keptMost.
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

// drop evicts key and advances generation so concurrent reads do not repopulate stale data.
func drop[K comparable, V any](d *disk, m *map[K]V, key K) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.generation++
	delete(*m, key)
}

// skillFile caches parsed SKILL.md metadata and UTF-8 validity.
type skillFile struct {
	version string
	// True if the file is valid UTF-8 (ignoring an optional BOM).
	strict bool
	// Parsed frontmatter and first non-heading body line.
	fm    Frontmatter
	first string
	// Quick-parsed declared name from the file header, or empty if omitted.
	name string
}

// readSkill reads and caches a SKILL.md file, re-reading only when its settled version changes.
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

// folderWalk records the directories, links, and SKILL.md paths observed during a directory walk.
type folderWalk struct {
	at time.Time
	// Folder walked, as given and with links resolved
	dir, root string
	folders   []folderTime
	links     []linkKind
	files     []string
	settled   bool
	// True when a folder that exists could not be listed, so the walk may have missed skills under it
	failed bool
}

// folderTime records a directory's version stamp and the entries a walk acts on, both read before the walk lists it.
type folderTime struct {
	path string
	// Path with links resolved
	real    string
	version string
	// Digest of the entries the walk acts on (folders, links, and SKILL.md), or empty when the folder could not be listed
	listing string
}

// linkKind records a symbolic link or Windows junction met during a walk and where it leads.
type linkKind struct {
	path, real string
	// Whether the walk treated the entry as a folder
	dir bool
	// True for a symbolic link, whose folder standing the walk read through the link, and false for a junction, whose standing its
	// parent's listing holds
	symlink bool
}

// holds reports whether the walk is settled, younger than catalogTTL, and still finds the same skills.
func (w folderWalk) holds(now time.Time) bool {
	return w.settled && now.Sub(w.at) < catalogTTL && w.still()
}

// still reports whether walking again would find the same skills: the walked folder resolves where it did, every folder keeps its
// version or at least the entries the walk acts on, and every link leads where it led. Bookkeeping files written beside skills change a
// folder's version without changing what the walk finds, so a changed version falls back to comparing the listing.
func (w folderWalk) still() bool {
	if fsx.Resolved(w.dir) != w.root {
		return false
	}
	for _, f := range w.folders {
		version := fsx.Version(f.path)
		if version == f.version {
			continue
		}
		if version == "" || f.listing == "" {
			return false
		}
		entries, err := os.ReadDir(f.path)
		if err != nil || entryMark(entries) != f.listing {
			return false
		}
	}
	for _, l := range w.links {
		if l.symlink && fsx.IsDir(l.path) != l.dir || fsx.Resolved(l.path) != l.real {
			return false
		}
	}
	return true
}

// same reports whether two walks of one folder saw the same folders, links, and SKILL.md files.
func (w folderWalk) same(other folderWalk) bool {
	return w.root == other.root && w.failed == other.failed && slices.Equal(w.folders, other.folders) &&
		slices.Equal(w.links, other.links) && slices.Equal(w.files, other.files)
}

// entryMark digests the entries of a folder that a walk acts on: folders, links, junctions, and SKILL.md, each with its type. Other
// files do not change what a walk finds, so they are left out.
func entryMark(entries []fs.DirEntry) string {
	var b []byte
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 || entry.Name() == "SKILL.md" {
			b = append(b, entry.Name()...)
			b = append(b, 0)
			b = strconv.AppendUint(b, uint64(entry.Type()), 10)
			b = append(b, 1)
		}
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// folderDigest caches plain and runtime-inclusive directory hashes under a tree fingerprint.
type folderDigest struct {
	fingerprint    string
	plain, runtime string
}

// fingerprint hashes the path, file type, and version stamp of every entry under dir, reporting whether every version is settled and
// whether every entry could be listed.
func fingerprint(dir string) (string, bool, bool) {
	var b strings.Builder
	settled, whole := true, true
	fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			whole = false
			b.WriteString(p)
			b.WriteString("\x00!\x01")
			return nil
		}
		version, still := fsx.Settled(filepath.Join(dir, filepath.FromSlash(p)))
		settled = settled && still
		if version == "" {
			b.WriteString(p)
			b.WriteString("\x00?\x01")
			return nil
		}
		fmt.Fprintf(&b, "%s\x00%d\x00%s\x01", p, d.Type(), version)
		return nil
	})
	return b.String(), settled, whole
}

// digestUnder returns a cached directory hash matching mark, or recomputes it via treeDigest, reporting whether every file could be read.
func digestUnder(dir, mark string, settled, runtime bool) (string, bool) {
	known, ok, generation := recall(kept, &kept.digests, dir)
	if !ok || !settled || known.fingerprint != mark {
		known = folderDigest{fingerprint: mark}
	}
	if runtime && known.runtime != "" {
		return known.runtime, true
	}
	if !runtime && known.plain != "" {
		return known.plain, true
	}
	digest, whole := treeDigest(os.DirFS(dir), ".", runtime)
	if !whole || !settled {
		return digest, whole
	}
	if runtime {
		known.runtime = digest
	} else {
		known.plain = digest
	}
	keep(kept, &kept.digests, generation, dir, known)
	return digest, true
}

// about caches the description parsed from a category's DESCRIPTION.md.
type about struct {
	version string
	text    string
}

// describedIn returns the one-line description from DESCRIPTION.md, caching settled files by version.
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

// bundleFile caches a parsed bundle file and its validity.
type bundleFile struct {
	version string
	bundle  Bundle
	ok      bool
	err     error
}

// treeSkill pairs a skill's name with its directory path inside a source tree.
type treeSkill struct {
	name, dir string
}

// readTreeSkills returns all skills in tree in path order, skipping excluded and support directories.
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

// sourceTree caches treeSkills along with the source directory fingerprint.
type sourceTree struct {
	mark   string
	skills []treeSkill
}

// treeSkillsOf returns skills for a source in path order, caching archives permanently and disk trees by fingerprint.
func treeSkillsOf(source Source) []treeSkill {
	if files, ok := source.Files.(*archive); ok {
		return files.skills()
	}
	if source.Dir == "" {
		return readTreeSkills(source.Files)
	}
	mark, settled, _ := fingerprint(source.Dir)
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

// skillWalk returns the walk of dir with its SKILL.md paths sorted, reusing the cached walk while it holds and caching settled walks.
// The walk may be shared with the cache, so callers only read it.
func skillWalk(dir string) folderWalk {
	now := time.Now()
	known, ok, generation := recall(kept, &kept.walks, dir)
	if ok && known.holds(now) {
		return known
	}
	record := folderWalk{at: now, dir: dir, root: fsx.Resolved(dir), settled: true}
	walk(dir, record.root, map[string]bool{}, &record, func(folder string, files []string) {
		if slices.Contains(files, "SKILL.md") {
			record.files = append(record.files, filepath.Join(folder, "SKILL.md"))
		}
	})
	slices.Sort(record.files)
	if record.settled {
		keep(kept, &kept.walks, generation, dir, record)
	}
	return record
}

// skillFiles returns sorted SKILL.md paths under dir, following directory symlinks and caching settled walks.
func skillFiles(dir string) []string {
	return slices.Clone(skillWalk(dir).files)
}

// readBundle reads and caches a settled bundle file; unreadable files are logged and not cached.
func readBundle(file string) (Bundle, bool, error) {
	current, settled := fsx.Settled(file)
	known, ok, generation := recall(kept, &kept.bundles, file)
	if settled && current != "" && ok && known.version == current {
		known.bundle.Skills = slices.Clone(known.bundle.Skills)
		return known.bundle, known.ok, known.err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		log.Warn().Str("path", file).AnErr("err", err).Msg("skills: failed to read bundle file")
		return Bundle{}, false, nil
	}
	bundle, usable, err := parseBundle(data, file)
	if settled && current != "" {
		keep(kept, &kept.bundles, generation, file, bundleFile{version: current, bundle: bundle, ok: usable, err: err})
	}
	bundle.Skills = slices.Clone(bundle.Skills)
	return bundle, usable, err
}
