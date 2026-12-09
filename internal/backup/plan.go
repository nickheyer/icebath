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

	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The system ignores the case of names, so an entry names a file in any case
var foldedNames = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

// What a backup is taken for, which decides what of each kind it holds
type purpose int

const (
	// An archive: data, state, and secrets while Keys and passwords is on, less what the settings leave out
	archive purpose = iota
	// An archive that stays on this computer, such as the one before an update: as an archive, its secrets always
	local
	// A quick snapshot: state and secrets, files over the size limit left out
	quick
	// Everything a backup could hold, for a look at the databases the features keep
	whole
)

// Names of the parts of a backup: what every profile shares, a profile's folder, and a place outside icebath's folder under the user's
// home or elsewhere
const (
	sharedPart   = "shared"
	profilesPart = "profiles"
	homePart     = "outside/home"
	rootPart     = "outside/root"
)

// An entry of a part, its path split into its names
type rule struct {
	names    []string
	kind     Kind
	database bool
	mixed    bool
	title    string
}

// Whether the rule covers the path of the names: its own names lead the path's, each a name or a pattern of one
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

// Whether the rule lies below the folder of the names, so the folder holds something it decides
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

// Patterns the rule's names hold, which make it less specific than one that names each
func (r rule) patterns() int {
	n := 0
	for _, name := range r.names {
		if strings.ContainsAny(name, "*?[") {
			n++
		}
	}
	return n
}

// Whether a name of a path is the name or pattern of a rule, in any case where the system ignores case
func matches(pattern, name string) bool {
	if pattern == name || foldedNames && strings.EqualFold(pattern, name) {
		return true
	}
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

// One part of an installation as a backup holds it
type part struct {
	// Name in a backup: shared, profiles/<name>, or a place outside under outside/home or outside/root
	name string
	// Profile the part is of, empty for the others
	profile string
	// Folder, or file of a part outside, on this computer
	dir   string
	rules []rule
}

// The most specific rule covering the path of the names, false when none does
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

// Whether a folder of the part holds nothing a backup takes, so the walk need not go in: what decides it is Never and no rule below it is
// anything else
func (p *part) barren(names []string) bool {
	decided, ok := p.decide(names)
	if !ok || decided.kind != Never {
		return false
	}
	return !slices.ContainsFunc(p.rules, func(r rule) bool { return r.kind != Never && r.below(names) })
}

// Whether a rule of the part names the file of the names as a SQLite database
func (p *part) databaseFile(names []string) bool {
	decided, ok := p.decide(names)
	return ok && decided.database && len(decided.names) == len(names)
}

// Whether the folder of the names is one sqlitex.CaptureRetired made beside a database to keep a retired write-ahead log, finished or still
// being filled: its name is the name of a database file followed by sqlitex.RetiredSuffix. No backup holds such a folder or any file in
// it, because a snapshot of the live database restored beside the captured log is the torn restore that leaving journals out prevents,
// and the capture moves only as a whole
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

// Adds an entry below the part's folder
func (p *part) add(rel string, kept Kept) {
	var names []string
	for _, name := range strings.Split(strings.Trim(path.Clean("/"+filepath.ToSlash(rel)), "/"), "/") {
		if name != "" {
			names = append(names, name)
		}
	}
	p.rules = append(p.rules, rule{names: names, kind: kept.Kind, database: kept.Database, mixed: kept.Mixed, title: kept.Title})
}

// Names of files that are no file of any feature but of the moment, never in a backup and never written over: lock files of pkg/fsx, which
// hold a pid at most, pid files, sockets, files half written, the copies of databases a restore writes beside them, the emergency copies
// of databases made before an update, and compiled Python
func passing(name string, size int64) bool {
	switch {
	case strings.HasSuffix(name, ".lock") && size <= 64:
		return true
	case strings.HasSuffix(name, ".pid"), strings.HasSuffix(name, ".sock"), strings.HasSuffix(name, ".partial"),
		strings.HasSuffix(name, ".tmp"), strings.HasSuffix(name, ".restore"), strings.HasSuffix(name, ".pyc"),
		strings.HasSuffix(name, ".pyo"):
		return true
	case strings.Contains(name, emergencyInfix):
		return true
	}
	return false
}

// Folders of what is fetched or built again wherever they lie, such as the packages of a Node or Python project, which no backup holds
var fetched = strs.Set("node_modules", "__pycache__", ".venv", "venv", "site-packages", ".tox", ".nox", ".pytest_cache", ".mypy_cache",
	".ruff_cache")

// Whether a file of the name, by its name alone, is a SQLite database
func databaseName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".db") || strings.HasSuffix(lower, ".sqlite") || strings.HasSuffix(lower, ".sqlite3") ||
		strings.HasSuffix(lower, ".db3")
}

// Journals SQLite keeps beside a database of a name, never copied with a copy of it
var journals = []string{"-wal", "-shm", "-journal"}

// credentialNames lists credential stores that features do not register. A backup treats them as credentials at any depth, and a profile
// export leaves them out.
var credentialNames = [][]string{{"auth.json"}, {".env"}, {".envrc"}, {".ssh"}, {".aws"}, {".gnupg"}, {".kube"}, {".docker"}, {".azure"},
	{".config", "gh"}, {".config", "gcloud"}}

// Whether the path of the names lies in a store of credentials, at any depth
func credential(names []string) bool {
	for _, store := range credentialNames {
		for at := 0; at+len(store) <= len(names); at++ {
			if slices.Equal(names[at:at+len(store)], store) {
				return true
			}
		}
	}
	return false
}

// One file a backup holds, or one a restore writes
type member struct {
	// Name in the backup, slash separated
	name string
	// Where it lies on this computer
	path     string
	kind     Kind
	database bool
	title    string
	// It holds credentials among what is no credential, which a backup without keys scrubs
	mixed bool
	// Text of a link, empty for a file
	link string
	size int64
	mode fs.FileMode
}

// What a backup holds and what it left out
type plan struct {
	members []member
	// Profiles whose folders it holds, and whether it holds what every profile shares
	profiles []string
	shared   bool
	secrets  bool
	// Titles of what the settings left out, files over the size limit of a snapshot, and whether one of those was a database
	left      []string
	skipped   []string
	oversized bool
}

// Every profile of the installation, the names asked for when there are some
func (b *Backup) named(asked []string) ([]string, error) {
	if len(asked) > 0 {
		return strs.Unique(asked), nil
	}
	return b.profiles.Names()
}

// The profiles of the names this installation has
func (b *Backup) present(names []string) []string {
	var out []string
	for _, name := range names {
		if b.profiles.Exists(name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// The parts of the installation for the profiles, with what every profile shares when shared: each with the entries every registrant
// names for it. Entries outside icebath's folder make parts of their own, kept with what every profile shares
func (b *Backup) parts(profiles []string, shared bool) ([]*part, error) {
	for _, name := range profiles {
		if !b.profiles.Exists(name) {
			return nil, fmt.Errorf("There is no profile named %s. Your profiles are in /profiles.", name)
		}
	}
	root := fsx.Resolved(b.root())
	common := &part{name: sharedPart, dir: b.root()}
	// What the settings and profile folders hold is never part of what every profile shares, nor are the backups themselves
	for _, never := range []string{profilesPart, "backups", "state-snapshots"} {
		common.add(never, Kept{Kind: Never})
	}
	if folder := fsx.Resolved(b.Folder()); fsx.Below(folder, root) {
		if rel, err := filepath.Rel(root, folder); err == nil {
			common.add(rel, Kept{Kind: Never})
		}
	}
	var out []*part
	outside := map[string]*part{}
	for _, name := range profiles {
		cfg := b.config.In(name)
		own := &part{name: profilesPart + "/" + name, profile: name, dir: b.config.ProfileDir(name)}
		for _, never := range []string{"backups", "state-snapshots"} {
			own.add(never, Kept{Kind: Never})
		}
		dir := fsx.Resolved(own.dir)
		for _, kept := range b.Keeps(cfg) {
			at := fsx.ExpandHome(kept.Path)
			if !filepath.IsAbs(at) {
				if kept.Shared {
					common.add(at, kept)
				} else {
					own.add(at, kept)
				}
				continue
			}
			resolved := fsx.Resolved(at)
			switch {
			case fsx.Within(resolved, dir):
				rel, _ := filepath.Rel(dir, resolved)
				own.add(rel, kept)
			case fsx.Within(resolved, root):
				rel, _ := filepath.Rel(root, resolved)
				common.add(rel, kept)
			default:
				place(outside, resolved, kept)
			}
		}
		out = append(out, own)
	}
	if !shared {
		return out, nil
	}
	out = append([]*part{common}, out...)
	for _, at := range slices.Sorted(maps.Keys(outside)) {
		if p := outside[at]; slices.ContainsFunc(p.rules, func(r rule) bool { return r.kind != Never }) {
			out = append(out, p)
		}
	}
	return out, nil
}

// Puts an entry outside icebath's folder into the part of the outside place holding it, a part of its own when none does
func place(outside map[string]*part, at string, kept Kept) {
	for dir, p := range outside {
		if fsx.Within(at, dir) {
			rel, _ := filepath.Rel(dir, at)
			p.add(rel, kept)
			return
		}
	}
	p := &part{name: outsideName(at), dir: at}
	p.add(".", kept)
	// Places already found inside this one become entries of it
	for dir, inner := range outside {
		if fsx.Below(dir, at) {
			rel, _ := filepath.Rel(at, dir)
			for _, r := range inner.rules {
				p.rules = append(p.rules, rule{names: append(strings.Split(filepath.ToSlash(rel), "/"), r.names...), kind: r.kind,
					database: r.database, mixed: r.mixed, title: r.title})
			}
			delete(outside, dir)
		}
	}
	outside[at] = p
}

// Name of a part outside icebath's folder: below the user's home by where it lies there, so it is restored under the home of whoever
// restores it, otherwise by its whole path
func outsideName(at string) string {
	if home, err := os.UserHomeDir(); err == nil && fsx.Below(at, fsx.Resolved(home)) {
		rel, _ := filepath.Rel(fsx.Resolved(home), at)
		return homePart + "/" + filepath.ToSlash(rel)
	}
	volume := strings.TrimSuffix(filepath.VolumeName(at), ":")
	return rootPart + "/" + strings.Trim(path.Join(volume, filepath.ToSlash(strings.TrimPrefix(at, filepath.VolumeName(at)))), "/")
}

// Where the part outside icebath's folder of the name lies on this computer, false for a name of no such part
func outsidePath(name string) (string, bool) {
	if rel, ok := strings.CutPrefix(name, homePart+"/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		return filepath.Join(home, filepath.FromSlash(rel)), true
	}
	if rel, ok := strings.CutPrefix(name, rootPart+"/"); ok {
		if volume, rest, cut := strings.Cut(rel, "/"); cut && len(volume) == 1 && filepath.VolumeName("C:") != "" {
			return filepath.FromSlash(volume + ":/" + rest), true
		}
		return filepath.FromSlash("/" + rel), true
	}
	return "", false
}

// What a backup of the parts holds for the purpose: every file each part's rules take, links recorded as links
func (b *Backup) plan(parts []*part, why purpose) plan {
	p := plan{shared: slices.ContainsFunc(parts, func(x *part) bool { return x.name == sharedPart })}
	for _, x := range parts {
		if x.profile != "" {
			p.profiles = append(p.profiles, x.profile)
		}
	}
	skip := b.config.GetStringSlice(backupconfig.Skip)
	p.secrets = why != archive || b.config.GetBool(backupconfig.Secrets)
	limit := int64(0)
	if why == quick {
		limit = int64(b.config.GetInt(backupconfig.Largest))
	}
	left := map[string]bool{}
	for _, x := range parts {
		info, err := os.Lstat(x.dir)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			if m, ok := p.take(x, nil, x.dir, info, why, skip, limit, left); ok {
				m.name = x.name
				p.members = append(p.members, m)
			}
			continue
		}
		filepath.WalkDir(x.dir, func(at string, entry fs.DirEntry, err error) error {
			if err != nil || at == x.dir {
				return nil
			}
			rel, err := filepath.Rel(x.dir, at)
			if err != nil {
				return nil
			}
			names := strings.Split(filepath.ToSlash(rel), "/")
			if entry.IsDir() {
				if fetched[entry.Name()] || x.barren(names) || x.retired(names) {
					return filepath.SkipDir
				}
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return nil
			}
			if m, ok := p.take(x, names, at, info, why, skip, limit, left); ok {
				m.name = x.name + "/" + filepath.ToSlash(rel)
				p.members = append(p.members, m)
			}
			return nil
		})
	}
	p.left = slices.Sorted(maps.Keys(left))
	return p
}

// Whether a backup for the purpose takes the file at the path, of the names below its part, and as what
func (p *plan) take(x *part, names []string, at string, info fs.FileInfo, why purpose, skip []string, limit int64,
	left map[string]bool) (member, bool) {
	name := filepath.Base(at)
	link := info.Mode()&fs.ModeSymlink != 0
	if !link && !info.Mode().IsRegular() || passing(name, info.Size()) {
		return member{}, false
	}
	decided, ok := x.decide(names)
	if !ok {
		decided = rule{kind: Data}
	}
	if decided.kind == Never {
		return member{}, false
	}
	// A rule of a database names its file, or a folder whose databases are named as SQLite names them
	database := !link && (databaseName(name) || decided.database && len(decided.names) == len(names))
	// A journal of a database is the database's, never a file of its own
	for _, journal := range journals {
		if stem, cut := strings.CutSuffix(name, journal); cut && (decided.database || databaseName(stem) || sqlitex.Sidecar(name)) {
			return member{}, false
		}
	}
	kind := decided.kind
	if kind != Secret && credential(names) {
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
	if link {
		target, err := os.Readlink(at)
		if err != nil {
			return member{}, false
		}
		m.link, m.size = target, 0
	}
	return m, true
}
