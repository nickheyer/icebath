package backup

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// foldedNames reports whether the host filesystem matches filenames case-insensitively.
var foldedNames = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

// folderLinksBlock is true on platforms where renaming a file over a directory symlink or junction fails.
var folderLinksBlock = runtime.GOOS == "windows"

// purpose determines which file kinds are included in a backup plan.
type purpose int

const (
	// archive includes Data, State, and optionally Secrets (unless excluded via settings).
	archive purpose = iota
	// local is an on-machine archive that always includes Secrets.
	local
	// quick is a lightweight snapshot of State and Secrets, skipping files above the size limit.
	quick
	// whole includes all non-Never files (used to enumerate feature databases).
	whole
)

// Top-level directory prefixes inside a backup archive or snapshot.
const (
	sharedPart   = "shared"
	profilesPart = "profiles"
	homePart     = "outside/home"
	rootPart     = "outside/root"
)

// rule is a compiled Kept path entry matched segment-by-segment.
type rule struct {
	names    []string
	kind     Kind
	database bool
	mixed    bool
	title    string
	// keeper holds the store at this path whole while it is copied or put back, or nil when no Holder declared the path.
	keeper *keeper
}

// covers reports whether r matches a prefix of path segments names.
func (r rule) covers(names []string) bool {
	if len(r.names) > len(names) {
		return false
	}
	for i, pattern := range r.names {
		if !matches(pattern, names[i]) {
			return false
		}
	}
	return true
}

// below reports whether r applies to a descendant path under directory segments names.
func (r rule) below(names []string) bool {
	if len(r.names) <= len(names) {
		return false
	}
	for i, name := range names {
		if !matches(r.names[i], name) {
			return false
		}
	}
	return true
}

// patterns counts wildcard segments in r so exact matches take precedence over globs.
func (r rule) patterns() int {
	n := 0
	for _, name := range r.names {
		if strings.ContainsAny(name, "*?[") {
			n++
		}
	}
	return n
}

// matches compares a rule segment pattern against a filename, honoring OS case-folding rules.
func matches(pattern, name string) bool {
	if pattern == name || foldedNames && strings.EqualFold(pattern, name) {
		return true
	}
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

// part represents a root directory or external path included in a backup along with its classification rules.
type part struct {
	// name is the backup root prefix: shared, profiles/<name>, outside/home/..., or outside/root/....
	name string
	// profile is the profile name for profile parts, or empty for shared/external parts.
	profile string
	// dir is the filesystem path on the local host.
	dir   string
	rules []rule
}

// decide returns the most specific matching rule for names, or false if none matches.
func (p *part) decide(names []string) (rule, bool) {
	var found rule
	ok := false
	for _, r := range p.rules {
		if !r.covers(names) {
			continue
		}
		if !ok || len(r.names) > len(found.names) || len(r.names) == len(found.names) && r.patterns() < found.patterns() {
			found, ok = r, true
		}
	}
	return found, ok
}

// barren reports whether directory names is excluded (Never) with no non-Never rules beneath it.
func (p *part) barren(names []string) bool {
	decided, ok := p.decide(names)
	if !ok || decided.kind != Never {
		return false
	}
	return !slices.ContainsFunc(p.rules, func(r rule) bool { return r.kind != Never && r.below(names) })
}

// databaseFile reports whether names matches an exact Database rule.
func (p *part) databaseFile(names []string) bool {
	decided, ok := p.decide(names)
	return ok && decided.database && len(decided.names) == len(names)
}

// retired reports whether names is a retired-WAL capture directory created by sqlitex.CaptureRetired.
// These directories are excluded from backups because restoring a live database alongside a captured WAL
// risks torn state, and captures are only managed as complete units.
func (p *part) retired(names []string) bool {
	if len(names) == 0 {
		return false
	}
	folder, name := names[:len(names)-1], names[len(names)-1]
	for from := 0; ; {
		at := strings.Index(name[from:], sqlitex.RetiredSuffix)
		if at < 0 {
			return false
		}
		stem := name[:from+at]
		if stem != "" && (databaseName(stem) || p.databaseFile(append(slices.Clone(folder), stem))) {
			return true
		}
		from += at + 1
	}
}

// add registers a Kept rule relative to the part's root directory.
func (p *part) add(rel string, kept Kept) {
	p.keep(rel, kept, nil)
}

// keep registers a Kept rule relative to the part's root directory, whose store k holds whole, or nil when no Holder declared it.
func (p *part) keep(rel string, kept Kept, k *keeper) {
	var names []string
	for _, name := range strings.Split(strings.Trim(path.Clean("/"+filepath.ToSlash(rel)), "/"), "/") {
		if name != "" {
			names = append(names, name)
		}
	}
	p.rules = append(p.rules, rule{names: names, kind: kept.Kind, database: kept.Database, mixed: kept.Mixed, title: kept.Title, keeper: k})
}

// passing reports whether name is an ephemeral lock, PID, socket, partial, temp, restore,
// pre-update emergency backup, damaged database copy, or compiled Python file that should never be backed up or overwritten.
// Small .lock files (up to 64 bytes) are treated as ephemeral locks. Larger .lock files are only treated
// as locks if lockRecord confirms a lock stamp, preserving dependency lockfiles such as uv.lock or Cargo.lock.
func passing(name string, size int64) bool {
	switch {
	case strings.HasSuffix(name, ".lock") && size <= 64:
		return true
	case strings.HasSuffix(name, ".pid"), strings.HasSuffix(name, ".sock"), strings.HasSuffix(name, ".partial"),
		strings.HasSuffix(name, ".tmp"), strings.HasSuffix(name, ".restore"), strings.HasSuffix(name, ".pyc"),
		strings.HasSuffix(name, ".pyo"):
		return true
	case strings.Contains(name, emergencyInfix), strings.Contains(name, damagedInfix):
		return true
	}
	return false
}

// lockRecord reports whether path is an active or empty stamped lock file (fsx.Stamped)
// that local processes may currently hold and backups should never copy or overwrite.
func lockRecord(path string) bool {
	return strings.HasSuffix(filepath.Base(path), ".lock") && fsx.Stamped(path)
}

// fetched lists reproducible dependency and cache directory names excluded from backups.
var fetched = []string{"node_modules", "__pycache__", ".venv", "venv", "site-packages", ".tox", ".nox", ".pytest_cache", ".mypy_cache",
	".ruff_cache"}

// databaseName reports whether name has a standard SQLite database extension.
func databaseName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".db") || strings.HasSuffix(lower, ".sqlite") || strings.HasSuffix(lower, ".sqlite3") ||
		strings.HasSuffix(lower, ".db3")
}

// journals lists SQLite sidecar suffixes omitted from backups because databases are copied via online backup.
var journals = []string{"-wal", "-shm", "-journal"}

// member describes a planned file or symlink to copy into a backup.
type member struct {
	// name is the slash-separated entry path inside the backup.
	name string
	// path is the local filesystem source path.
	path     string
	kind     Kind
	database bool
	title    string
	// mixed marks files scrubbed when creating a secret-free archive.
	mixed bool
	// link holds the symlink target, or "" for regular files.
	link string
	size int64
	mode fs.FileMode
	// held is the store a Holder keeps whole that the file is in, or nil.
	held *group
	// staged is a copy of the file made while its store was held, which the archive reads instead of path, or "".
	staged string
}

// plan holds the resolved file list and exclusions for a backup run.
type plan struct {
	members []member
	// Included profile names, shared state flag, and secrets flag.
	profiles []string
	shared   bool
	secrets  bool
	// Credential locations core and the plugins know; an entry naming one is a Secret at any depth.
	credentials config.Secrets
	// Excluded titles, size-skipped file paths, and whether any database was skipped for size.
	left      []string
	skipped   []string
	oversized bool
	// why, skip and limit are what the files were listed for, the titles settings leave out, and the size above which a file is
	// skipped (0 for none), kept so a held store is listed again the same way.
	why   purpose
	skip  []string
	limit int64
	// groups holds each store a Holder keeps whole found while listing, by key; prior names, by key, the stores the caller of the backup
	// holds already ("") or could not hold (the reason).
	groups map[string]*group
	prior  map[string]string
}

// named returns deduplicated asked profile names, or all profiles when asked is empty.
func (b *Backup) named(asked []string) ([]string, error) {
	if len(asked) > 0 {
		return strs.Unique(asked), nil
	}
	return b.profileNames()
}

// present filters names to profiles that currently exist in this installation.
func (b *Backup) present(names []string) []string {
	var out []string
	for _, name := range names {
		if b.profileExists(name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// parts builds backup parts and classification rules for profiles (and shared/external roots when shared is true).
func (b *Backup) parts(profiles []string, shared bool) ([]*part, error) {
	for _, name := range profiles {
		if !b.profileExists(name) {
			return nil, fmt.Errorf("Profile %s does not exist. Manage profiles in /profiles.", name)
		}
	}
	return b.buildParts(profiles, shared), nil
}

// buildParts constructs shared, profile, and external backup parts without requiring every profile directory to exist yet.
func (b *Backup) buildParts(profiles []string, shared bool) []*part {
	root := fsx.Resolved(b.root())
	common := &part{name: sharedPart, dir: b.root()}
	// Exclude profile directories, backup and snapshot storage, the files a restore staged instead of putting in place, and the archives
	// clients uploaded from the shared root, so none is backed up again and no restored member is written among them.
	for _, never := range []string{profilesPart, "backups", "state-snapshots", parkedPart, UploadsFolder} {
		common.add(never, Kept{Kind: Never})
	}
	if folder := fsx.Resolved(b.Folder()); fsx.Below(folder, root) {
		if rel, err := filepath.Rel(root, folder); err == nil {
			common.add(rel, Kept{Kind: Never})
		}
	}
	var out []*part
	outside := map[string]*part{}
	applySharedAndOutside := func(cfg *config.Config, own *part, dir string) {
		for id, registrant := range b.all() {
			holder, holds := registrant.(Holder)
			for _, kept := range registrant.Keeps(cfg) {
				var k *keeper
				if holds {
					k = &keeper{holder: holder, id: id, cfg: cfg, kept: kept}
				}
				at := fsx.ExpandHome(kept.Path)
				if !filepath.IsAbs(at) {
					if kept.Shared {
						common.keep(at, kept, k)
					} else if own != nil {
						own.keep(at, kept, k)
					}
					continue
				}
				resolved := fsx.Resolved(at)
				switch {
				case own != nil && dir != "" && fsx.Within(resolved, dir):
					rel, _ := filepath.Rel(dir, resolved)
					own.keep(rel, kept, k)
				case fsx.Within(resolved, root):
					rel, _ := filepath.Rel(root, resolved)
					common.keep(rel, kept, k)
				default:
					place(outside, resolved, kept, k)
				}
			}
		}
	}
	for _, name := range profiles {
		cfg := b.config.In(name)
		own := &part{name: profilesPart + "/" + name, profile: name, dir: b.config.ProfileDir(name)}
		for _, never := range []string{"backups", "state-snapshots"} {
			own.add(never, Kept{Kind: Never})
		}
		applySharedAndOutside(cfg, own, fsx.Resolved(own.dir))
		out = append(out, own)
	}
	if shared && len(profiles) == 0 {
		applySharedAndOutside(b.config, nil, "")
	}
	if !shared {
		return out
	}
	out = append([]*part{common}, out...)
	for _, at := range slices.Sorted(maps.Keys(outside)) {
		if p := outside[at]; slices.ContainsFunc(p.rules, func(r rule) bool { return r.kind != Never }) {
			out = append(out, p)
		}
	}
	return out
}

// place adds an external path rule, whose store k holds whole (or nil), into an existing enclosing outside part, or creates a new one.
func place(outside map[string]*part, at string, kept Kept, k *keeper) {
	for dir, p := range outside {
		if fsx.Within(at, dir) {
			rel, _ := filepath.Rel(dir, at)
			p.keep(rel, kept, k)
			return
		}
	}
	p := &part{name: outsideName(at), dir: at}
	p.keep(".", kept, k)
	// Merge any existing child outside parts into the new parent part.
	for dir, inner := range outside {
		if fsx.Below(dir, at) {
			rel, _ := filepath.Rel(at, dir)
			for _, r := range inner.rules {
				r.names = append(strings.Split(filepath.ToSlash(rel), "/"), r.names...)
				p.rules = append(p.rules, r)
			}
			delete(outside, dir)
		}
	}
	outside[at] = p
}

// outsideName maps an external path to a portable backup prefix under outside/home or outside/root.
func outsideName(at string) string {
	if home, err := os.UserHomeDir(); err == nil && fsx.Below(at, fsx.Resolved(home)) {
		rel, _ := filepath.Rel(fsx.Resolved(home), at)
		return homePart + "/" + filepath.ToSlash(rel)
	}
	volume := strings.TrimSuffix(filepath.VolumeName(at), ":")
	return rootPart + "/" + strings.Trim(path.Join(volume, filepath.ToSlash(strings.TrimPrefix(at, filepath.VolumeName(at)))), "/")
}

// outsidePath maps an external backup prefix back to a local host path.
func outsidePath(name string) (string, bool) {
	if rel, ok := strings.CutPrefix(name, homePart+"/"); ok {
		local := filepath.FromSlash(rel)
		if rel == "" || rel == "." || !filepath.IsLocal(local) {
			return "", false
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		return filepath.Join(home, local), true
	}
	if rel, ok := strings.CutPrefix(name, rootPart+"/"); ok {
		if volume, rest, cut := strings.Cut(rel, "/"); cut && len(volume) == 1 && filepath.VolumeName("C:") != "" {
			local := filepath.FromSlash(rest)
			if rest == "" || rest == "." || !filepath.IsLocal(local) {
				return "", false
			}
			return filepath.Join(volume+":\\", local), true
		}
		local := filepath.FromSlash(rel)
		if rel == "" || rel == "." || !filepath.IsLocal(local) {
			return "", false
		}
		return filepath.Join(string(filepath.Separator), local), true
	}
	return "", false
}

// plan walks parts and filters files according to purpose and exclusion settings.
func (b *Backup) plan(parts []*part, why purpose) plan {
	p := plan{shared: slices.ContainsFunc(parts, func(x *part) bool { return x.name == sharedPart })}
	for _, x := range parts {
		if x.profile != "" {
			p.profiles = append(p.profiles, x.profile)
		}
	}
	p.why, p.skip, p.groups = why, b.config.GetStringSlice(backupconfig.Skip), map[string]*group{}
	p.secrets = why != archive || b.config.GetBool(backupconfig.Secrets)
	p.credentials = b.config.Secrets()
	if why == quick {
		p.limit = int64(b.config.GetInt(backupconfig.Largest))
	}
	left := map[string]bool{}
	for _, x := range parts {
		dir := x.dir
		info, err := os.Lstat(dir)
		// A part is the folder its path leads to. A link or a junction at that path itself is followed, as everything that reads or
		// writes below it does, and only a link or a junction inside the folder is carried as a link and never entered.
		if err == nil && info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			if followed := fsx.Resolved(dir); fsx.IsDir(followed) {
				dir = followed
			}
		}
		p.list(x, dir, dir, left)
	}
	p.left = slices.Sorted(maps.Keys(left))
	return p
}

// list adds to p the members of part x, whose folder is dir, found at from and below it, recording for each the store a Holder keeps
// whole that it is in.
func (p *plan) list(x *part, dir, from string, left map[string]bool) {
	if from == dir {
		info, err := os.Lstat(dir)
		if err != nil {
			return
		}
		if !info.IsDir() {
			if m, ok := p.taking(x, dir, nil, dir, info, left); ok {
				m.name = x.name
				p.members = append(p.members, m)
			}
			return
		}
	}
	filepath.WalkDir(from, func(at string, entry fs.DirEntry, err error) error {
		if err != nil || at == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, at)
		if err != nil {
			return nil
		}
		names := strings.Split(filepath.ToSlash(rel), "/")
		if entry.IsDir() {
			if slices.Contains(fetched, entry.Name()) || x.barren(names) || x.retired(names) {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if m, ok := p.taking(x, dir, names, at, info, left); ok {
			m.name = x.name + "/" + filepath.ToSlash(rel)
			p.members = append(p.members, m)
		}
		return nil
	})
}

// taking is take with p's settings for the file at, the path names in part x whose folder is dir, recording the store a Holder keeps
// whole that it is in. A file of such a store that is too large to copy is kept with the store rather than in p, since the store is
// measured again when it is listed under its hold.
func (p *plan) taking(x *part, dir string, names []string, at string, info fs.FileInfo, left map[string]bool) (member, bool) {
	h := p.grouped(x, dir, names)
	skipped, oversized := len(p.skipped), p.oversized
	m, ok := p.take(x, names, at, info, p.why, p.skip, p.limit, left)
	if h != nil && len(p.skipped) > skipped {
		h.skipped, h.oversized = append(h.skipped, p.skipped[skipped:]...), h.oversized || p.oversized && !oversized
		p.skipped, p.oversized = p.skipped[:skipped], oversized
	}
	m.held = h
	return m, ok
}

// take evaluates a single file or symlink against part rules and backup filters.
func (p *plan) take(x *part, names []string, at string, info fs.FileInfo, why purpose, skip []string, limit int64,
	left map[string]bool) (member, bool) {
	name := filepath.Base(at)
	link := info.Mode()&fs.ModeSymlink != 0
	// Windows junctions are stored as directory symlinks in the backup archive.
	junction := ""
	if !link && info.Mode()&fs.ModeIrregular != 0 {
		junction, link = fsx.LinkText(x.dir, at, info.Mode())
	}
	if !link && !info.Mode().IsRegular() || passing(name, info.Size()) || !link && lockRecord(at) {
		return member{}, false
	}
	decided, ok := x.decide(names)
	if !ok {
		decided = rule{kind: Data}
	}
	if decided.kind == Never {
		return member{}, false
	}
	// Mark regular files matching database extensions or explicit database rules as databases.
	database := !link && (databaseName(name) || decided.database && len(decided.names) == len(names))
	// Skip SQLite journal sidecars because databases are copied via online backup.
	for _, journal := range journals {
		if stem, cut := strings.CutSuffix(name, journal); cut && (decided.database || databaseName(stem) || sqlitex.Sidecar(name)) {
			return member{}, false
		}
	}
	kind := decided.kind
	if kind != Secret && p.credentials.Marked(strings.Join(names, "/")) {
		kind = Secret
	}
	switch {
	case kind == Secret && !p.secrets:
		return member{}, false
	case why == quick && kind == Data:
		return member{}, false
	case why == archive && kind == Data && decided.title != "" && slices.Contains(skip, decided.title):
		left[decided.title] = true
		return member{}, false
	case limit > 0 && info.Size() > limit:
		p.skipped = append(p.skipped, at)
		p.oversized = p.oversized || database
		return member{}, false
	}
	m := member{path: at, kind: kind, database: database, title: decided.title, mixed: decided.mixed, size: info.Size(),
		mode: info.Mode().Perm()}
	switch {
	case junction != "":
		// The link the junction stands for: the text it keeps, or the way to its folder from where it is.
		m.link, m.size = junction, 0
	case link:
		target, err := os.Readlink(at)
		if err != nil {
			return member{}, false
		}
		// Store symlink targets with forward slashes for cross-platform restores.
		m.link, m.size = filepath.ToSlash(target), 0
	}
	return m, true
}
