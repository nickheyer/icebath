package skills

import (
	"cmp"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// catalogTTL caps how long a cached catalog is reused when its signature matches, ensuring config-based visibility updates appear promptly.
const catalogTTL = 30 * time.Second

// catalogBurst avoids re-statting directories across rapid consecutive lookups in a single operation.
const catalogBurst = 2 * time.Second

// Skill name resolution statuses.
const (
	// Unique means the skill loads unambiguously by name.
	Unique = "unique"
	// Shadowed means a higher-precedence root or identical sibling copy overrides this skill.
	Shadowed = "shadowed"
	// Ambiguous means another skill in the same precedence tier shares this name; load by relative path.
	Ambiguous = "ambiguous"
)

// Entry describes a discovered skill and its resolved load name and status.
type Entry struct {
	// Declared name, defaulting to the directory name.
	Name        string
	Description string
	// Top-level subfolder when nested two or more levels below the profile or an external directory.
	Category string
	Tier     int
	// Root directory where the skill was found.
	Root string
	// Path to SKILL.md.
	Path string
	// Skill directory path relative to Root, using forward slashes.
	Rel string
	// Whether platform, environment, and app constraints allow offering this skill.
	Visible bool
	Status  string
	// Name used to load the skill, or empty if unloadable.
	Load        string
	Frontmatter Frontmatter
}

// Dir returns the directory containing the skill's SKILL.md.
func (e Entry) Dir() string {
	return filepath.Dir(e.Path)
}

// catalogCache is a scanned catalog before the disabled and hidden filters, shared by every filter variant.
type catalogCache struct {
	signature string
	at        time.Time
	entries   []Entry
	// Scan that produced entries, counted per process
	serial uint64
}

// scanning tracks an in-flight catalog scan so concurrent callers share its result.
type scanning struct {
	done    chan struct{}
	listing catalogCache
	// State generation the scan started under
	generation uint64
}

// shownCatalog is the catalog one filter variant last returned, with the mark it is filtered under and the scan it comes from.
type shownCatalog struct {
	mark    string
	serial  uint64
	entries []Entry
}

// Forget invalidates all cached catalogs and disk caches so subsequent reads scan disk. Every skill write calls it, so it also tells
// clients that the skills moved.
func (r *Registry) Forget() {
	r.Refresh()
	r.changed("")
}

// Refresh invalidates all cached catalogs and disk caches so subsequent reads scan disk, for a caller that changed nothing itself, such
// as a session prompt refresh, so clients are not told the skills moved.
func (r *Registry) Refresh() {
	r.forgetCatalogs()
	kept.forget()
}

// forgetCatalogs clears cached catalogs so the next listing re-scans skill directories.
func (r *Registry) forgetCatalogs() {
	st := r.shared()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.catalogs, st.scans, st.shown = nil, nil, nil
	st.generation++
}

// fileVersions hashes path and version metadata for every file under dir, reporting whether all were settled.
func fileVersions(dir string) (string, bool) {
	var b strings.Builder
	settled := true
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			b.WriteString(p)
			b.WriteString("\x00!\x01")
			return nil
		}
		version, still := fsx.Settled(p)
		b.WriteString(p)
		b.WriteString("\x00")
		b.WriteString(version)
		b.WriteString("\x01")
		settled = settled && still
		return nil
	})
	return b.String(), settled
}

// signature computes a cache key from the SKILL.md files the root walks found with their versions (every file of a trusted project
// skill, which its security scan reads), the locks that decide which folders load under a locked name, and the current OS. Each walk
// holds against the disk before it is passed in, so the files listed are the files a scan would find. An unsettled walk or file adds
// the current time so the next lookup scans again.
func (s *Scope) signature(roots []root, walks []folderWalk) string {
	var b strings.Builder
	settled := true
	for i, r := range roots {
		fmt.Fprintf(&b, "%s\x01%d\x02", r.dir, r.tier)
		settled = settled && walks[i].settled
		for _, skillMD := range walks[i].files {
			if r.tier == TierProject {
				versions, still := fileVersions(filepath.Dir(skillMD))
				b.WriteString(versions)
				settled = settled && still
				continue
			}
			version, still := fsx.Settled(skillMD)
			b.WriteString(skillMD + "\x00" + version + "\x01")
			settled = settled && still
		}
	}
	if !settled {
		fmt.Fprintf(&b, "\x02%d", time.Now().UnixNano())
	}
	return b.String() + "\x03" + s.lockMark() + "\x03" + runtime.GOOS
}

// lockMark describes the locks that decide which folders load under a locked name, each with its folders and whether they exist, or the
// failure to read the lock record, so a cached catalog or index is not reused across a change to them.
func (s *Scope) lockMark() string {
	guarded, err := s.guarded()
	if err != nil {
		return "unreadable"
	}
	var marks []string
	for name, folders := range guarded {
		mark := name
		for _, folder := range folders {
			mark += fmt.Sprintf("\x00%s\x00%t", folder, fsx.Exists(folder))
		}
		marks = append(marks, mark)
	}
	slices.Sort(marks)
	return strings.Join(marks, "\x01")
}

// sorted returns the true keys of set in sorted order.
func sorted(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for name, on := range set {
		if on {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// categoryDirs returns the profile skills directory followed by configured external directories.
func (s *Scope) categoryDirs() []string {
	return append([]string{s.Dir()}, s.External()...)
}

// category extracts the top-level subfolder name when skillMD is nested at least two levels below any dir.
func category(skillMD string, dirs []string) string {
	for _, dir := range dirs {
		rel, err := filepath.Rel(dir, skillMD)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		if parts := strings.Split(filepath.ToSlash(rel), "/"); len(parts) >= 3 {
			return parts[0]
		}
	}
	return ""
}

// scan parses a single SKILL.md entry, returning false if its name or description is not a valid string.
func (s *Scope) scan(skillMD string, tier int, rootDir string, categoryDirs []string) (Entry, bool) {
	file, ok := readSkill(skillMD)
	if !ok {
		log.Debug().Str("path", skillMD).Msg("skills: failed to read skill file")
		return Entry{}, false
	}
	fm := file.fm
	var raw any = file.first
	if config.Truthy(fm["description"]) {
		raw = fm["description"]
	}
	description := ""
	switch d := raw.(type) {
	case string:
		description = d
	case []any, map[string]any:
	default:
		log.Debug().Str("path", skillMD).Msg("skills: skipping skill with non-string description")
		return Entry{}, false
	}
	name := filepath.Base(filepath.Dir(skillMD))
	if v, ok := fm["name"]; ok {
		declared, isText := v.(string)
		if !isText {
			log.Debug().Str("path", skillMD).Msg("skills: skipping skill with non-string name")
			return Entry{}, false
		}
		name = declared
	}
	rel, err := filepath.Rel(rootDir, filepath.Dir(skillMD))
	if err != nil {
		rel = filepath.Dir(skillMD)
	}
	return Entry{
		Name:        name,
		Description: description,
		Category:    category(skillMD, categoryDirs),
		Tier:        tier,
		Root:        rootDir,
		Path:        skillMD,
		Rel:         filepath.ToSlash(rel),
		Visible:     s.compatible(fm),
		Frontmatter: fm,
	}, true
}

// firstLine returns the first non-empty, non-heading line of body.
func firstLine(body string) string {
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			return line
		}
	}
	return ""
}

// rank orders copies within the same root: SKILL.md before flat markdown files, shallower paths first.
func rank(skillMD, rootDir string) [2]int {
	flat := 0
	if filepath.Base(skillMD) != "SKILL.md" {
		flat = 1
	}
	depth := 0
	if rel, err := filepath.Rel(rootDir, skillMD); err == nil {
		depth = len(strings.Split(filepath.ToSlash(rel), "/"))
	}
	return [2]int{flat, depth}
}

// candidate represents a potential target for a skill name lookup.
type candidate struct {
	tier int
	root string
	rank [2]int
	path string
}

// pick selects the winning candidate and returns all top-tier contenders, or -1 if contenders differ.
func pick(candidates []candidate) (int, []int) {
	top := slices.MinFunc(candidates, func(a, b candidate) int { return cmp.Compare(a.tier, b.tier) }).tier
	var contenders []int
	for i, c := range candidates {
		if c.tier == top {
			contenders = append(contenders, i)
		}
	}
	if len(contenders) == 1 {
		return contenders[0], contenders
	}
	sameRoot := true
	var paths []string
	for _, i := range contenders {
		sameRoot = sameRoot && candidates[i].root == candidates[contenders[0]].root
		paths = append(paths, candidates[i].path)
	}
	if sameRoot && same(paths) {
		ranked := slices.Clone(contenders)
		slices.SortStableFunc(ranked, func(a, b int) int {
			ra, rb := candidates[a].rank, candidates[b].rank
			return cmp.Or(cmp.Compare(ra[0], rb[0]), cmp.Compare(ra[1], rb[1]))
		})
		if candidates[ranked[0]].rank != candidates[ranked[1]].rank {
			return ranked[0], contenders
		}
	}
	return -1, contenders
}

// resolveEntries assigns Status and Load for each entry by declared name, directory name, and relative path. A locked name loads
// only from its recorded folders while at least one exists: any other entry declaring that name is ignored as a copy, and other entries
// with that folder name or path do not claim the name. When the lock record cannot be read, higher tiers do not shadow lower tiers on a
// shared name because copies cannot be distinguished from locked originals.
func (s *Scope) resolveEntries(entries []Entry) []Entry {
	out := slices.Clone(entries)
	owners := map[string][]int{}
	for i, e := range out {
		for _, alias := range strs.Unique([]string{e.Name, filepath.Base(e.Dir()), e.Rel}) {
			owners[alias] = append(owners[alias], i)
		}
	}
	guarded, err := s.guarded()
	damaged := err != nil
	var roots []string
	for _, e := range out {
		if !slices.Contains(roots, e.Root) {
			roots = append(roots, e.Root)
		}
	}
	copied := map[int]bool{}
	// A locked skill's folder name and path are guarded like its name, so no copy takes it by either.
	for name, folders := range aliased(guarded, roots) {
		owners[name] = slices.DeleteFunc(owners[name], func(i int) bool {
			if heldIn(out[i].Dir(), folders) {
				return false
			}
			copied[i] = copied[i] || out[i].Name == name
			return true
		})
	}
	for alias, indexes := range owners {
		owners[alias] = slices.DeleteFunc(indexes, func(i int) bool { return copied[i] })
	}
	winner := map[string]int{}
	for alias, indexes := range owners {
		if len(indexes) == 0 {
			continue
		}
		candidates := make([]candidate, len(indexes))
		for k, j := range indexes {
			candidates[k] = candidate{out[j].Tier, out[j].Root, rank(out[j].Path, out[j].Root), out[j].Path}
		}
		won, _ := pick(candidates)
		if damaged && slices.ContainsFunc(candidates, func(c candidate) bool { return c.tier != candidates[0].tier }) {
			won = -1
		}
		if won < 0 {
			winner[alias] = -1
		} else {
			winner[alias] = indexes[won]
		}
	}
	for i := range out {
		name := out[i].Name
		if copied[i] {
			out[i].Status, out[i].Load = Shadowed, ""
			if s.registry.first("copy\x00" + out[i].Path) {
				log.Warn().Str("skill", name).Str("path", out[i].Path).
					Msg("skills: ignored copy of a locked skill outside its locked folders")
			}
			continue
		}
		var higher []string
		for _, j := range owners[name] {
			if !damaged && out[j].Tier < out[i].Tier {
				higher = append(higher, out[j].Path)
			}
		}
		switch {
		case len(higher) > 0 || winner[name] != -1 && winner[name] != i:
			out[i].Status, out[i].Load = Shadowed, ""
			if len(higher) > 0 && s.registry.first("shadow\x00"+out[i].Path+"\x00"+strings.Join(sortedList(higher), "\x00")) &&
				!slices.ContainsFunc(higher, func(p string) bool { return same([]string{out[i].Path, p}) }) {
				log.Warn().Str("skill", name).Str("path", out[i].Path).
					Msg("skills: skill shadowed by higher-precedence copy (project > profile > create_dir > external_dirs)")
			}
		case winner[name] == i:
			out[i].Status, out[i].Load = Unique, name
		default:
			out[i].Status, out[i].Load = Ambiguous, ""
			if won, ok := winner[out[i].Rel]; ok && won == i {
				out[i].Load = out[i].Rel
			}
		}
	}
	return out
}

// catalog returns resolved entries for all searched roots, optionally including disabled or incompatible skills. Every filter variant
// filters the same shared scan.
func (s *Scope) catalog(withDisabled, withHidden bool) []Entry {
	disabled := map[string]bool{}
	if !withDisabled {
		disabled = s.Disabled()
	}
	all, key, generation := s.listed()
	var entries []Entry
	for _, e := range all.entries {
		if (e.Visible || withHidden) && !disabled[e.Name] && (e.Load == "" || !disabled[e.Load]) {
			entries = append(entries, e)
		}
	}
	mark := all.signature + "\x03" + strings.Join(sorted(disabled), "\x01")
	s.noticed(fmt.Sprint(key, withDisabled, withHidden), mark, all.serial, generation, entries)
	return entries
}

// listed returns the resolved entries under the searched roots before the disabled and hidden filters, with the cache key and the
// state generation they belong to. A cached listing is reused within catalogBurst, and within catalogTTL while the root walks still
// hold and every skill file keeps its version. Otherwise the roots are scanned once for every caller waiting on the same key, reusing
// the walks the check already made.
func (s *Scope) listed() (catalogCache, string, uint64) {
	roots := s.searched()
	var dirs []string
	for _, r := range roots {
		dirs = append(dirs, r.dir)
	}
	key := fmt.Sprint(s.Toolsets["kanban"], s.Platform, dirs)
	now := time.Now()
	st := s.registry.shared()
	st.mu.Lock()
	cached, ok := st.catalogs[key]
	going := st.scans[key]
	generation := st.generation
	st.mu.Unlock()
	if ok && now.Sub(cached.at) < catalogBurst {
		return cached, key, generation
	}
	// Wait for an in-flight scan of the same catalog to share its result.
	if going != nil {
		<-going.done
		return going.listing, key, going.generation
	}
	walks := make([]folderWalk, len(roots))
	for i, r := range roots {
		walks[i] = skillWalk(r.dir)
	}
	sig := s.signature(roots, walks)
	if ok && cached.signature == sig && now.Sub(cached.at) < catalogTTL {
		return cached, key, generation
	}
	st.mu.Lock()
	if going := st.scans[key]; going != nil {
		st.mu.Unlock()
		<-going.done
		return going.listing, key, going.generation
	}
	st.serial++
	listing := catalogCache{signature: sig, at: now, serial: st.serial}
	mine := &scanning{done: make(chan struct{}), listing: listing, generation: st.generation}
	if st.scans == nil {
		st.scans = map[string]*scanning{}
	}
	st.scans[key] = mine
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		if st.scans[key] == mine {
			delete(st.scans, key)
		}
		st.mu.Unlock()
		close(mine.done)
	}()
	mine.listing.entries = s.scanned(roots, walks)
	st.mu.Lock()
	// Skip caching if Forget was called while the scan was running.
	if st.generation == mine.generation {
		if st.catalogs == nil {
			st.catalogs = map[string]catalogCache{}
		}
		st.catalogs[key] = mine.listing
	}
	st.mu.Unlock()
	return mine.listing, key, mine.generation
}

// noticed remembers the catalog a filter variant returned under mark from scan serial. A variant whose last read had another mark and
// listed other skills has met a change made outside icebath, such as a skill dropped in by hand or a disabled skill edited into the
// settings file, so a skills change is raised. A catalog read before the last Forget is neither remembered nor compared.
func (s *Scope) noticed(variant, mark string, serial, generation uint64, entries []Entry) {
	st := s.registry.shared()
	st.mu.Lock()
	last, had := st.shown[variant]
	if st.generation != generation || had && last.mark == mark && last.serial == serial {
		st.mu.Unlock()
		return
	}
	if st.shown == nil {
		st.shown = map[string]shownCatalog{}
	}
	st.shown[variant] = shownCatalog{mark: mark, serial: serial, entries: slices.Clone(entries)}
	st.mu.Unlock()
	if had && last.mark != mark && !sameEntries(last.entries, entries) {
		profile := ""
		if s.Config != nil {
			profile = s.Config.Profile()
		}
		s.registry.changed(profile)
	}
}

// sameEntries reports whether two catalogs list the same skills under the same load names, files, descriptions and standing.
func sameEntries(a, b []Entry) bool {
	return slices.EqualFunc(a, b, func(x, y Entry) bool {
		return x.Load == y.Load && x.Name == y.Name && x.Path == y.Path && x.Description == y.Description && x.Visible == y.Visible &&
			x.Status == y.Status
	})
}

// scanned parses the SKILL.md files each root's walk found, leaving quarantined project skills out, and resolves their load names.
func (s *Scope) scanned(roots []root, walks []folderWalk) []Entry {
	categoryDirs := s.categoryDirs()
	var scanned []Entry
	for i, rt := range roots {
		files := walks[i].files
		if rt.tier == TierProject {
			files = s.unquarantined(files)
		}
		for _, skillMD := range files {
			if entry, ok := s.scan(skillMD, rt.tier, rt.dir, categoryDirs); ok {
				scanned = append(scanned, entry)
			}
		}
	}
	return s.resolveEntries(scanned)
}

// Loadable returns loadable skills sorted by category and load name.
func (s *Scope) Loadable(withDisabled bool) []Entry {
	var out []Entry
	for _, e := range s.catalog(withDisabled, false) {
		if e.Load != "" {
			out = append(out, e)
		}
	}
	slices.SortStableFunc(out, func(a, b Entry) int { return cmp.Or(cmp.Compare(a.Category, b.Category), cmp.Compare(a.Load, b.Load)) })
	return out
}

// loadsAs reports whether skillMD loads under rel when hidden and disabled skills are included.
func (s *Scope) loadsAs(skillMD, rel string) bool {
	return slices.ContainsFunc(s.catalog(true, true), func(e Entry) bool { return e.Path == skillMD && e.Load == rel })
}
