package skills

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// optOutMarker is the profile file that limits seeded skill syncing to essential skills.
const optOutMarker = ".no-bundled-skills"

// packaged represents a skill from a seeded or offered source tree.
type packaged struct {
	name string
	dir  string
	tree fs.FS
	// Source providing this skill, used for diagnostics.
	source Source
}

// display formats a tree-relative path for display.
func (p packaged) display(rel string) string {
	if p.source.Dir != "" {
		return filepath.Join(p.source.Dir, filepath.FromSlash(rel))
	}
	return p.source.Name + "/" + rel
}

// treeExcluded reports whether rel passes through an excluded or skill support directory.
func treeExcluded(tree fs.FS, rel string) bool {
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if excluded[part] {
			return true
		}
	}
	for i := 1; i < len(parts)-1; i++ {
		if slices.Contains(supportDirs, parts[i]) && treeFile(tree, strings.Join(parts[:i], "/")+"/SKILL.md") {
			return true
		}
	}
	return false
}

func treeFile(tree fs.FS, p string) bool {
	info, err := fs.Stat(tree, p)
	return err == nil && info.Mode().IsRegular()
}

// treePaths returns all paths under dir in tree sorted component-wise.
func treePaths(tree fs.FS, dir string) []string {
	var out []string
	fs.WalkDir(tree, dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && p != dir {
			out = append(out, p)
		}
		return nil
	})
	slices.SortStableFunc(out, func(a, b string) int { return slices.Compare(strings.Split(a, "/"), strings.Split(b, "/")) })
	return out
}

// shipped returns deduplicated skills from registered sources of kind, keeping the first per name.
func (s *Scope) shipped(kind Kind) []packaged {
	var out []packaged
	seen := map[string]bool{}
	for _, source := range s.registry.kind(s.Config, kind) {
		for _, t := range treeSkillsOf(source) {
			if !seen[t.name] {
				seen[t.name] = true
				out = append(out, packaged{name: t.name, dir: t.dir, tree: source.Files, source: source})
			}
		}
	}
	return out
}

// treeHash computes an MD5 digest of files under dir in tree, excluding runtime caches unless runtime is true.
func treeHash(tree fs.FS, dir string, runtime bool) string {
	digest, _ := treeDigest(tree, dir, runtime)
	return digest
}

// treeDigest computes the MD5 digest of dir and reports whether every file was readable.
func treeDigest(tree fs.FS, dir string, runtime bool) (string, bool) {
	h := md5.New()
	whole := true
	for _, p := range treePaths(tree, dir) {
		if !runtime && runtimeCache(tree, p, dir) || !treeFile(tree, p) {
			continue
		}
		data, err := fs.ReadFile(tree, p)
		if err != nil {
			whole = false
			break
		}
		rel := p
		if dir != "." {
			rel = strings.TrimPrefix(p, dir+"/")
		}
		h.Write([]byte(rel))
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)), whole
}

// dirHash computes the cached content digest for an on-disk skill directory.
func dirHash(dir string) string {
	mark, settled := fingerprint(dir)
	return digestUnder(dir, mark, settled, false)
}

// pristine reports whether dir matches origin, either directly or including runtime caches from older copies.
func pristine(dir, origin string) bool {
	if origin == "" {
		return false
	}
	mark, settled := fingerprint(dir)
	return digestUnder(dir, mark, settled, false) == origin || digestUnder(dir, mark, settled, true) == origin
}

// treeFiles returns relative file paths under dir in tree, excluding runtime caches.
func treeFiles(tree fs.FS, dir string) []string {
	out := []string{}
	for _, p := range treePaths(tree, dir) {
		if !runtimeCache(tree, p, dir) && treeFile(tree, p) {
			rel := p
			if dir != "." {
				rel = strings.TrimPrefix(p, dir+"/")
			}
			out = append(out, rel)
		}
	}
	return out
}

func (s *Scope) manifestPath() string { return filepath.Join(s.Dir(), manifestRecord) }

// manifest reads .bundled_manifest mapping tracked built-in skill names to their installed digests.
func (s *Scope) manifest() (map[string]string, error) {
	out := map[string]string{}
	entries, err := lines(s.manifestPath())
	if err != nil {
		return nil, err
	}
	for _, line := range entries {
		if name, digest, ok := strings.Cut(line, ":"); ok {
			out[strings.TrimSpace(name)] = strings.TrimSpace(digest)
		} else {
			out[line] = ""
		}
	}
	return out, nil
}

func (s *Scope) writeManifest(entries map[string]string) error {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		b.WriteString(name)
		b.WriteString(":")
		b.WriteString(entries[name])
		b.WriteString("\n")
	}
	return fsx.Replace(s.manifestPath(), []byte(b.String()), 0o644)
}

// Synced summarizes the results of syncing built-in skills into a profile.
type Synced struct {
	// Newly copied skills.
	Copied []string
	// Unmodified tracked skills updated to a newer bundled version.
	Updated []string
	// Skills left unchanged or skipped.
	Skipped int
	// User-modified skills preserved as-is.
	Modified []string
	// Removed upstream skills pruned from the manifest.
	Cleaned []string
	// Skills suppressed by the curator and skipped.
	Suppressed []string
	// Unmodified skills moved to match new bundled paths.
	Relocated []string
	// Skills deferred to external directories.
	Deferred []string
	// Hand-installed optional skills recorded in the hub lock.
	Backfilled []string
	// Total bundled skills evaluated.
	Total int
	// True if the profile opted out of non-essential bundled skills.
	OptedOut bool
	// User-facing errors or action items encountered during sync.
	Problems []string
	// Skill folders written, moved, or removed by sync so the locked-skill seal accepts these internal changes
	wrote []string
}

// problem appends a formatted notice to Problems.
func (st *Synced) problem(format string, args ...any) {
	st.Problems = append(st.Problems, fmt.Sprintf(format, args...))
}

// externalIndex returns folder and declared names of skills present in external directories.
func (s *Scope) externalIndex() map[string]bool {
	out := map[string]bool{}
	for _, dir := range s.External() {
		for _, skillMD := range skillFiles(dir) {
			out[filepath.Base(filepath.Dir(skillMD))] = true
			out[readName(skillMD, "")] = true
		}
	}
	delete(out, "")
	return out
}

// Seed runs Sync once per process for the active profile.
func (s *Scope) Seed(ctx context.Context) error {
	st := s.registry.shared()
	st.mu.Lock()
	done := st.synced[s.Home()]
	st.mu.Unlock()
	if done {
		return nil
	}
	// Seeding writes the profile's skills folder, so a call that seeds starts first.
	s.started(ctx)
	if _, err := s.Sync(ctx); err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.synced == nil {
		st.synced = map[string]bool{}
	}
	st.synced[s.Home()] = true
	return nil
}

// Sync synchronizes seeded built-in skills into the profile skills directory while preserving user modifications and deletions.
func (s *Scope) Sync(ctx context.Context) (*Synced, error) {
	result := &Synced{OptedOut: fsx.Exists(filepath.Join(s.Home(), optOutMarker))}
	if len(s.registry.kind(s.Config, Seeded)) == 0 {
		return result, nil
	}
	if err := os.MkdirAll(s.Dir(), 0o755); err != nil {
		return nil, err
	}
	// The lock record's file lock comes first, then the sync lock, the order every writer takes them in.
	ctx, done, err := s.Writing(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { done(append(result.wrote, s.manifestPath(), lockPath(s.Dir()))...) }()
	_, release, err := hold(ctx, filepath.Join(s.Dir(), locksFolder, "sync.lock"))
	if err != nil {
		return nil, err
	}
	defer release()
	shipped := s.shipped(Seeded)
	if result.OptedOut {
		shipped = slices.DeleteFunc(shipped, func(p packaged) bool { return !Essential[p.name] })
	}
	result.Total = len(shipped)
	suppressed, err := s.Suppressed()
	if err != nil {
		return nil, err
	}
	external := s.externalIndex()
	manifest, err := s.manifest()
	if err != nil {
		return nil, err
	}
	var index map[string][]string
	var hubPaths map[string]bool
	for _, p := range shipped {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if suppressed[p.name] && !Essential[p.name] {
			result.Suppressed = append(result.Suppressed, p.name)
			continue
		}
		dest := filepath.Join(s.Dir(), filepath.FromSlash(p.dir))
		digest := treeHash(p.tree, p.dir, false)
		if recoverBackup(dest) {
			result.wrote = append(result.wrote, dest)
		}
		if _, tracked := manifest[p.name]; tracked && !fsx.Exists(dest) {
			if index == nil {
				index, hubPaths = s.installedByName(), s.hubPaths()
			}
			if s.follow(result, manifest, index, hubPaths, p.name, dest) {
				result.Relocated = append(result.Relocated, p.name)
			}
		}
		_, tracked := manifest[p.name]
		switch {
		case external[p.name]:
			if err := s.deferTo(result, manifest, p.name, dest, digest); err != nil {
				return nil, err
			}
		case !tracked:
			s.install(result, manifest, p, dest, digest)
		case fsx.Exists(dest):
			s.refresh(result, manifest, p, dest, digest)
		default:
			result.Skipped++
		}
	}
	if !result.OptedOut {
		s.clean(result, manifest, shipped)
	}
	s.describeCategories(shipped, result.OptedOut)
	if err := s.writeManifest(manifest); err != nil {
		return nil, err
	}
	backfilled, err := s.backfill(result)
	if err != nil {
		return nil, err
	}
	result.Backfilled = backfilled
	s.registry.Forget()
	return result, nil
}

// installedByName maps declared skill names in Dir to their directory paths.
func (s *Scope) installedByName() map[string][]string {
	out := map[string][]string{}
	for _, skillMD := range skillFiles(s.Dir()) {
		dir := filepath.Dir(skillMD)
		name := readName(skillMD, filepath.Base(dir))
		out[name] = append(out[name], dir)
	}
	return out
}

// hubPaths returns relative install paths from .hub/lock.json without surrounding slashes.
func (s *Scope) hubPaths() map[string]bool {
	out := map[string]bool{}
	lock, err := ReadLock(s.Dir())
	if err != nil {
		return out
	}
	for _, entry := range lock.Installed {
		if entry != nil && entry.InstallPath != "" {
			out[strings.Trim(entry.InstallPath, "/")] = true
		}
	}
	return out
}

// rel returns p relative to Dir using forward slashes, or false if outside Dir.
func (s *Scope) rel(p string) (string, bool) {
	rel, err := filepath.Rel(s.Dir(), p)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// follow moves an unmodified seeded skill from a previous location to dest if its source path moved.
func (s *Scope) follow(result *Synced, manifest map[string]string, index map[string][]string, hubPaths map[string]bool, name, dest string) bool {
	origin := manifest[name]
	if origin == "" {
		return false
	}
	destRel, _ := s.rel(dest)
	for _, dir := range index[name] {
		rel, ok := s.rel(dir)
		if dir == dest || !fsx.IsDir(dir) || !ok || hubPaths[rel] {
			continue
		}
		if !pristine(dir, origin) {
			result.problem("%s moved to %s, but your edited copy in %s stays in place and is not updated. Reset it in /skills to move to the new location.", name, destRel, rel)
			continue
		}
		err := move(dir, dest)
		result.wrote = append(result.wrote, dir, dest)
		if err != nil {
			result.problem("%s moved to %s, but your copy in %s could not follow it there: %s.", name, destRel, rel, pathError(err))
			return false
		}
		return true
	}
	return false
}

// backupOf returns dest with its extension replaced by .bak.
func backupOf(dest string) string {
	return withExt(dest, ".bak")
}

// recoverBackup restores an orphaned .bak directory left behind by an interrupted update, reporting whether it moved one.
func recoverBackup(dest string) bool {
	if orphan := backupOf(dest); fsx.Exists(orphan) && !fsx.Exists(dest) {
		move(orphan, dest)
		return true
	}
	return false
}

// deferTo removes an unmodified bundled copy when an external directory provides the same skill.
func (s *Scope) deferTo(result *Synced, manifest map[string]string, name, dest, digest string) error {
	result.Deferred = append(result.Deferred, name)
	result.Skipped++
	if fsx.Exists(dest) && dirHash(dest) == digest {
		result.wrote = append(result.wrote, dest)
		if err := s.removeTree(dest); err != nil {
			return err
		}
		delete(manifest, name)
	}
	return nil
}

// install copies a new built-in skill to dest unless a user skill already occupies that path.
func (s *Scope) install(result *Synced, manifest map[string]string, p packaged, dest, digest string) {
	if fsx.Exists(dest) {
		result.Skipped++
		if dirHash(dest) == digest {
			manifest[p.name] = digest
		} else {
			result.problem("%s is a new built-in skill, but you already have a skill with that name, so yours stays. Reset it in /skills to use the built-in skill instead.", p.name)
		}
		return
	}
	result.wrote = append(result.wrote, dest)
	if err := copyTree(p.tree, p.dir, dest, false, false); err != nil {
		result.problem("%s could not be copied: %s.", p.name, pathError(err))
		return
	}
	result.Copied = append(result.Copied, p.name)
	manifest[p.name] = digest
}

// refresh updates an unmodified tracked built-in skill when the shipped version changes.
func (s *Scope) refresh(result *Synced, manifest map[string]string, p packaged, dest, digest string) {
	origin := manifest[p.name]
	if origin != "" && digest == origin {
		result.Skipped++
		return
	}
	if origin == "" {
		manifest[p.name] = dirHash(dest)
		result.Skipped++
		return
	}
	if !pristine(dest, origin) {
		result.Modified = append(result.Modified, p.name)
		return
	}
	result.wrote = append(result.wrote, dest)
	if err := s.replace(p, dest); err != nil {
		result.problem("%s could not be updated: %s.", p.name, pathError(err))
		return
	}
	manifest[p.name] = digest
	result.Updated = append(result.Updated, p.name)
}

// replace atomically swaps dest with a fresh copy of p, restoring the backup if copying fails.
func (s *Scope) replace(p packaged, dest string) error {
	aside := backupOf(dest)
	if fsx.Exists(aside) {
		if err := s.removeTree(aside); err != nil {
			return err
		}
	}
	if err := os.Rename(dest, aside); err != nil {
		return err
	}
	if err := copyTree(p.tree, p.dir, dest, false, false); err != nil {
		if fsx.Exists(dest) {
			s.removeTree(dest)
		}
		if !fsx.Exists(dest) {
			return errors.Join(err, os.Rename(aside, dest))
		}
		return err
	}
	return s.removeTree(aside)
}

// clean drops manifest entries for removed built-in skills that are no longer on disk or archived.
func (s *Scope) clean(result *Synced, manifest map[string]string, shipped []packaged) {
	var gone []string
	for name := range manifest {
		if !slices.ContainsFunc(shipped, func(p packaged) bool { return p.name == name }) {
			gone = append(gone, name)
		}
	}
	if len(gone) == 0 {
		return
	}
	slices.Sort(gone)
	present := map[string]bool{}
	for name := range s.installedByName() {
		present[name] = true
	}
	if entries, err := os.ReadDir(s.ArchiveDir()); err == nil {
		for _, entry := range entries {
			if fsx.IsDir(filepath.Join(s.ArchiveDir(), entry.Name())) {
				present[entry.Name()] = true
			}
		}
	}
	for _, name := range gone {
		if !present[name] {
			result.Cleaned = append(result.Cleaned, name)
			delete(manifest, name)
		}
	}
}

// describeCategories copies missing DESCRIPTION.md files for shipped skill categories.
func (s *Scope) describeCategories(shipped []packaged, essential bool) {
	var only map[string]bool
	if essential {
		only = map[string]bool{}
		for _, p := range shipped {
			only[path.Dir(p.dir)] = true
		}
	}
	for _, source := range s.registry.kind(s.Config, Seeded) {
		for _, p := range treePaths(source.Files, ".") {
			if path.Base(p) != "DESCRIPTION.md" || only != nil && !only[path.Dir(p)] {
				continue
			}
			dest := filepath.Join(s.Dir(), filepath.FromSlash(p))
			if fsx.Exists(dest) {
				continue
			}
			if os.MkdirAll(filepath.Dir(dest), 0o755) == nil {
				copyFile(source.Files, p, dest)
			}
		}
	}
}

// removeTree deletes p inside Dir without following links, opening up folders nobody can write if the first removal is refused.
func (s *Scope) removeTree(p string) error {
	target, root := fsx.Resolved(p), fsx.Resolved(s.Dir())
	if target == root || !fsx.Within(target, root) {
		return fmt.Errorf("Refusing to remove %s outside %s.", target, root)
	}
	return fsx.RemoveTree(p)
}

// offered pairs a packaged offered skill with its relative install path.
type offered struct {
	packaged
	installPath string
}

// offers returns skills from Offered sources in path order, excluding unsafe paths.
func (s *Scope) offers() []offered {
	var out []offered
	for _, source := range s.registry.kind(s.Config, Offered) {
		for _, t := range treeSkillsOf(source) {
			if t.dir == "." || strings.HasPrefix(t.dir, "/") || traversal(t.dir) {
				continue
			}
			out = append(out, offered{packaged: packaged{name: t.name, dir: t.dir, tree: source.Files, source: source}, installPath: t.dir})
		}
	}
	return out
}

// backfill records matching hand-installed official optional skills in .hub/lock.json.
func (s *Scope) backfill(result *Synced) ([]string, error) {
	all := s.offers()
	if len(all) == 0 {
		return []string{}, nil
	}
	lock, err := ReadLock(s.Dir())
	if err != nil && result != nil {
		result.problem("%s The optional skills were not checked.", strs.Full(err.Error()))
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	recorded := map[string]bool{}
	for _, entry := range lock.Installed {
		if entry != nil {
			recorded[entry.InstallPath] = true
		}
	}
	backfilled := []string{}
	var byFolder map[string][]string
	for _, o := range all {
		lockName := path.Base(o.dir)
		if lock.Installed[lockName] != nil || recorded[o.installPath] {
			continue
		}
		install := o.installPath
		dest := filepath.Join(s.Dir(), filepath.FromSlash(install))
		if !fsx.IsDir(dest) {
			if byFolder == nil {
				byFolder = s.foldersByName()
			}
			found := byFolder[lockName]
			if len(found) != 1 {
				continue
			}
			rel, ok := s.rel(found[0])
			if !ok {
				continue
			}
			dest, install = found[0], rel
		}
		if recorded[install] || dirHash(dest) != treeHash(o.tree, o.dir, false) {
			continue
		}
		stamp := now()
		lock.Installed[lockName] = &Installed{
			Source: "official", Identifier: "official/" + install, Trust: "builtin", Verdict: "backfilled", ContentHash: ContentHash(dest),
			InstallPath: install, Files: treeFiles(os.DirFS(dest), "."), Metadata: map[string]any{"backfilled_from": "optional-skills"},
			InstalledAt: stamp, UpdatedAt: stamp,
		}
		recorded[install] = true
		backfilled = append(backfilled, lockName)
	}
	if len(backfilled) > 0 {
		if err := WriteLock(s.Dir(), lock); err != nil {
			return nil, err
		}
	}
	return backfilled, nil
}

// foldersByName maps directory base names to skill paths strictly inside Dir.
func (s *Scope) foldersByName() map[string][]string {
	out := map[string][]string{}
	root := fsx.Resolved(s.Dir())
	for _, skillMD := range skillFiles(s.Dir()) {
		if dir := filepath.Dir(skillMD); fsx.Within(fsx.Resolved(dir), root) {
			out[filepath.Base(dir)] = append(out[filepath.Base(dir)], dir)
		}
	}
	return out
}

// Repaired summarizes an optional skill repair operation.
type Repaired struct {
	Restored   []string
	Backfilled []string
	// Relative paths of conflicting copies moved aside to backups.
	BackedUp []string
	// Backup directory path, or empty if no backups were created.
	BackupDir string
}

// Repair records matching optional skills in the hub lock and optionally restores clean official copies after backing up conflicts.
func (s *Scope) Repair(name string, restore bool) (*Repaired, error) {
	all := s.offers()
	var targets []offered
	switch {
	case len(all) > 0 && (name == "all" || name == "*"):
		targets = all
	default:
		for _, o := range all {
			if o.name == name || path.Base(o.dir) == name {
				targets = []offered{o}
				break
			}
		}
		if len(targets) == 0 {
			if len(all) == 0 {
				return nil, errors.New("Optional skills directory is missing. Set Optional under Skills or ICEBATH_OPTIONAL_SKILLS.")
			}
			return nil, errors.New("Unknown optional skill: " + name + ".")
		}
	}
	result := &Repaired{Restored: []string{}, BackedUp: []string{}}
	_, done, err := s.Writing(context.Background())
	if err != nil {
		return nil, err
	}
	// Report moved, restored, and hub-lock paths so the locked-skill seal accepts these internal changes.
	wrote := []string{lockPath(s.Dir())}
	defer func() { done(wrote...) }()
	backupRoot := filepath.Join(s.Dir(), restoreFolder, "official-optional-"+time.Now().UTC().Format("20060102-150405"))
	if restore {
		for _, o := range targets {
			dest := filepath.Join(s.Dir(), filepath.FromSlash(o.installPath))
			canonical := fsx.Exists(dest) && dirHash(dest) == treeHash(o.tree, o.dir, false)
			folder := path.Base(o.dir)
			for _, skillMD := range skillFiles(s.Dir()) {
				dir := filepath.Dir(skillMD)
				if dir != dest && fsx.Exists(dir) && (filepath.Base(dir) == folder || readName(skillMD, filepath.Base(dir)) == o.name) {
					wrote = append(wrote, dir)
					rel, err := s.moveAside(dir, backupRoot)
					if err != nil {
						return nil, err
					}
					result.BackedUp = append(result.BackedUp, rel)
				}
			}
			wrote = append(wrote, dest)
			if fsx.Exists(dest) && !canonical {
				rel, err := s.moveAside(dest, backupRoot)
				if err != nil {
					return nil, err
				}
				result.BackedUp = append(result.BackedUp, rel)
			}
			if !fsx.Exists(dest) {
				if err := copyTree(o.tree, o.dir, dest, false, false); err != nil {
					return nil, err
				}
				result.Restored = append(result.Restored, folder)
			}
		}
	}
	backfilled, err := s.backfill(nil)
	if err != nil {
		return nil, err
	}
	result.Backfilled = backfilled
	if len(result.BackedUp) > 0 {
		result.BackupDir = backupRoot
	}
	s.registry.Forget()
	return result, nil
}

// moveAside moves dir into backupRoot under its relative path, disambiguating collisions numerically.
func (s *Scope) moveAside(dir, backupRoot string) (string, error) {
	rel, err := filepath.Rel(s.Dir(), dir)
	if err != nil {
		return "", err
	}
	target := filepath.Join(backupRoot, rel)
	for n := 1; fsx.Lexists(target); n++ {
		target = filepath.Join(backupRoot, filepath.Dir(rel), fmt.Sprintf("%s-%d", filepath.Base(rel), n))
	}
	return filepath.ToSlash(rel), move(dir, target)
}

// seeded returns the packaged Seeded skill matching name.
func (s *Scope) seeded(name string) (packaged, bool) {
	for _, p := range s.shipped(Seeded) {
		if p.name == name {
			return p, true
		}
	}
	return packaged{}, false
}

// Reset re-enables automatic updates for a built-in skill, optionally replacing the local copy with the shipped version first.
func (s *Scope) Reset(ctx context.Context, name string, restore bool) (string, *Synced, error) {
	ctx, done, err := s.Writing(ctx)
	if err != nil {
		return "", nil, err
	}
	var wrote []string
	defer func() { done(append(wrote, s.manifestPath())...) }()
	manifest, err := s.manifest()
	if err != nil {
		return "", nil, err
	}
	_, tracked := manifest[name]
	p, shipped := s.seeded(name)
	if !tracked && !shipped {
		return "", nil, fmt.Errorf("%s is not a built-in skill. Manage hub skills in /skills.", name)
	}
	deleted := false
	if restore {
		if !shipped {
			return "", nil, fmt.Errorf("%s is no longer a built-in skill; kept existing copy.", name)
		}
		dest := filepath.Join(s.Dir(), filepath.FromSlash(p.dir))
		if deleted = fsx.Exists(dest); deleted {
			wrote = append(wrote, dest)
			if err := s.removeTree(dest); err != nil {
				return "", nil, fmt.Errorf("Failed to delete %s: %s. Nothing changed.", dest, pathError(err))
			}
		}
	}
	if tracked {
		delete(manifest, name)
		if err := s.writeManifest(manifest); err != nil {
			return "", nil, err
		}
	}
	synced, err := s.Sync(ctx)
	if err != nil {
		return "", nil, err
	}
	switch {
	case !restore:
		return fmt.Sprintf("%s will receive updates again from your current copy.", name), synced, nil
	case deleted:
		return fmt.Sprintf("Replaced %s with the built-in version.", name), synced, nil
	}
	return fmt.Sprintf("Installed built-in skill %s.", name), synced, nil
}

// BundledFor returns the built-in skill name for a bare name or bundled repo path, or empty if unmatched.
func (s *Scope) BundledFor(identifier string) string {
	ident := strings.Trim(strings.TrimSpace(identifier), "/")
	lowered := strings.ToLower(ident)
	if strings.Contains(ident, "/") && !strings.HasPrefix(lowered, "nickheyer/icebath/pkg/skills/bundled/") && !strings.HasPrefix(lowered, "skills-sh/nickheyer/icebath/") {
		return ""
	}
	name := ident[strings.LastIndex(ident, "/")+1:]
	if _, ok := s.seeded(name); ok {
		return name
	}
	return ""
}

// Ensured describes the outcome of ensuring a built-in skill is active.
type Ensured struct {
	Action string
	// Installed skill directory path, or empty if external or shadowed.
	Path string
	// Advisory message for the user, if any.
	Message string
}

// Ensure ensures a built-in skill is active, restoring it and clearing curator suppression if missing.
func (s *Scope) Ensure(ctx context.Context, name string) (Ensured, error) {
	p, ok := s.seeded(name)
	if !ok {
		return Ensured{}, fmt.Errorf("Unknown built-in skill: %s.", name)
	}
	if s.HubInstalled(name) {
		return Ensured{Action: "hub_shadowed", Message: fmt.Sprintf("%s is a built-in skill, but a hub skill with the same name shadows it. Remove the hub skill in /skills to restore the built-in version.", name)}, nil
	}
	dest := filepath.Join(s.Dir(), filepath.FromSlash(p.dir))
	skillMD := filepath.Join(dest, "SKILL.md")
	if dirs := s.installedByName()[name]; len(dirs) > 0 {
		return Ensured{Action: "present", Path: dirs[0]}, nil
	}
	if s.externalIndex()[name] {
		return Ensured{Action: "present"}, nil
	}
	refuse := func(reason string) (Ensured, error) {
		return Ensured{}, fmt.Errorf("Failed to copy built-in skill %s to %s: %s.", name, dest, strings.TrimSuffix(reason, "."))
	}
	ctx, done, err := s.Writing(ctx)
	if err != nil {
		return Ensured{}, err
	}
	defer done(dest, s.manifestPath())
	for at := dest; fsx.Within(at, s.Dir()) && at != filepath.Clean(s.Dir()); at = filepath.Dir(at) {
		if redirect(at) {
			return refuse("destination traverses a symlink")
		}
	}
	if fsx.Lexists(skillMD) {
		return refuse("directory already contains another SKILL.md")
	}
	if fsx.Exists(dest) {
		linked := false
		filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
			linked = linked || err == nil && redirect(p)
			return nil
		})
		if linked {
			return refuse("existing directory contains a symlink")
		}
	}
	if err := copyTree(p.tree, p.dir, dest, true, true); err != nil {
		return refuse(pathError(err))
	}
	manifest, err := s.manifest()
	if err != nil {
		return Ensured{}, err
	}
	manifest[name] = treeHash(p.tree, p.dir, false)
	if err := s.writeManifest(manifest); err != nil {
		return Ensured{}, err
	}
	if err := s.suppress(ctx, name, false); err != nil {
		return Ensured{}, err
	}
	if err := s.setState(ctx, name, StateActive, nil); err != nil {
		return Ensured{}, err
	}
	s.registry.Forget()
	return Ensured{Action: "restored", Path: dest}, nil
}

// Modified returns sorted names of tracked built-in skills modified by the user.
func (s *Scope) Modified() ([]string, error) {
	manifest, err := s.manifest()
	if err != nil {
		return nil, err
	}
	return s.modifiedOf(manifest), nil
}

// Tracked returns all tracked built-in skill names and sorted names of user-modified skills.
func (s *Scope) Tracked() (map[string]bool, []string, error) {
	manifest, err := s.manifest()
	if err != nil {
		return nil, nil, err
	}
	builtin := map[string]bool{}
	for name := range manifest {
		builtin[name] = true
	}
	return builtin, s.modifiedOf(manifest), nil
}

// modifiedOf returns sorted names of manifest-tracked skills with on-disk contents differing from origin.
func (s *Scope) modifiedOf(manifest map[string]string) []string {
	out := []string{}
	for _, p := range s.shipped(Seeded) {
		dest := filepath.Join(s.Dir(), filepath.FromSlash(p.dir))
		if origin := manifest[p.name]; origin != "" && fsx.Exists(dest) && !pristine(dest, origin) {
			out = append(out, p.name)
		}
	}
	slices.Sort(out)
	return out
}

// FileDiff describes a file-level difference between a local built-in skill copy and the shipped version.
type FileDiff struct {
	Path string
	// Status is added, removed, modified, or binary.
	Status string
	// Unified diff for modified text files.
	Diff string
}

// Diff compares the profile copy of built-in skill name against the shipped version file by file.
func (s *Scope) Diff(name string) ([]FileDiff, error) {
	p, ok := s.seeded(name)
	if !ok {
		return nil, fmt.Errorf("%s is not a built-in skill. View hub skills in /skills.", name)
	}
	dest := filepath.Join(s.Dir(), filepath.FromSlash(p.dir))
	if !fsx.Exists(dest) {
		return nil, fmt.Errorf("No local copy of %s found at %s.", name, dest)
	}
	yours, stock := treeFiles(os.DirFS(dest), "."), treeFiles(p.tree, p.dir)
	all := strs.Unique(slices.Concat(yours, stock))
	slices.Sort(all)
	out := []FileDiff{}
	for _, rel := range all {
		switch {
		case !slices.Contains(stock, rel):
			out = append(out, FileDiff{Path: rel, Status: "added"})
			continue
		case !slices.Contains(yours, rel):
			out = append(out, FileDiff{Path: rel, Status: "removed"})
			continue
		}
		mine, errMine := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
		theirs, errTheirs := fs.ReadFile(p.tree, p.dir+"/"+rel)
		textual := errMine == nil && errTheirs == nil && utf8.Valid(mine) && utf8.Valid(theirs) && !strings.ContainsRune(string(mine), 0) && !strings.ContainsRune(string(theirs), 0)
		switch {
		case !textual && (string(mine) != string(theirs) || (errMine == nil) != (errTheirs == nil)):
			out = append(out, FileDiff{Path: rel, Status: "binary"})
		case textual && string(mine) != string(theirs):
			out = append(out, FileDiff{Path: rel, Status: "modified", Diff: diff.Unified(textLines(string(theirs)), textLines(string(mine)), "stock/"+rel, "yours/"+rel, 3)})
		}
	}
	return out, nil
}

// textLines splits text into lines, preserving trailing newlines on each line.
func textLines(text string) []string {
	var out []string
	for line := range strings.Lines(text) {
		out = append(out, line)
	}
	return out
}

// OptOut enables or disables built-in skill syncing for the profile, returning a status message and whether state changed.
func (s *Scope) OptOut(on bool) (string, bool, error) {
	marker := filepath.Join(s.Home(), optOutMarker)
	had := fsx.Exists(marker)
	var err error
	switch {
	case on && !had:
		err = fsx.Write(marker, []byte("Built-in skill syncing is disabled for this profile.\nDelete this file to re-enable it.\n"), 0o644)
	case !on && had:
		err = os.Remove(marker)
	}
	if err != nil {
		return "", false, fmt.Errorf("Failed to update marker file %s: %s.", marker, pathError(err))
	}
	switch {
	case on && !had:
		return "Built-in skill syncing is now disabled for this profile.", true, nil
	case on:
		return "Built-in skill syncing is already disabled for this profile.", false, nil
	case had:
		return "Built-in skill syncing is enabled for this profile on next startup.", true, nil
	}
	return "Built-in skill syncing is already enabled for this profile.", false, nil
}

// Kept describes a tracked built-in skill retained during RemovePristine and why.
type Kept struct {
	Name   string
	Reason string
}

// RemovePristine deletes unmodified tracked built-in skills while preserving user-modified copies.
func (s *Scope) RemovePristine(dry bool) ([]string, []Kept, error) {
	_, done, err := s.Writing(context.Background())
	if err != nil {
		return nil, nil, err
	}
	wrote := []string{s.manifestPath()}
	defer func() { done(wrote...) }()
	manifest, err := s.manifest()
	if err != nil {
		return nil, nil, err
	}
	removed, kept := []string{}, []Kept{}
	// Also prune manifest entries for already-deleted directories.
	forgotten := false
	for _, name := range slices.Sorted(maps.Keys(manifest)) {
		p, ok := s.seeded(name)
		if !ok {
			kept = append(kept, Kept{name, "no bundled source (removed upstream)"})
			continue
		}
		dest := filepath.Join(s.Dir(), filepath.FromSlash(p.dir))
		if !fsx.Exists(dest) {
			if !dry {
				delete(manifest, name)
				forgotten = true
			}
			continue
		}
		if !pristine(dest, manifest[name]) {
			kept = append(kept, Kept{name, "user-modified (preserved)"})
			continue
		}
		if !dry {
			wrote = append(wrote, dest)
			if err := s.removeTree(dest); err != nil {
				kept = append(kept, Kept{name, "delete failed: " + pathError(err)})
				continue
			}
			delete(manifest, name)
		}
		removed = append(removed, name)
	}
	if !dry && (len(removed) > 0 || forgotten) {
		if err := s.writeManifest(manifest); err != nil {
			return nil, nil, err
		}
		s.registry.Forget()
	}
	return removed, kept, nil
}

// Builtin returns the set of built-in skill names tracked in the manifest.
func (s *Scope) Builtin() (map[string]bool, error) {
	manifest, err := s.manifest()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for name := range manifest {
		out[name] = true
	}
	return out, nil
}

// OptOutMarker returns the path to the profile's built-in opt-out marker file.
func (s *Scope) OptOutMarker() string {
	return filepath.Join(s.Home(), optOutMarker)
}
