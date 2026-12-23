package skills

import (
	"bytes"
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

	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
		if excludedDir(part) {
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

// treePaths returns all paths under dir in tree sorted component-wise, which callers only read. An archive answers from the list of its
// paths it makes once.
func treePaths(tree fs.FS, dir string) []string {
	if a, ok := tree.(*archive); ok {
		return a.under(dir)
	}
	return walkPaths(tree, dir)
}

// walkPaths walks dir in tree and returns every path under it sorted component-wise.
func walkPaths(tree fs.FS, dir string) []string {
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
	return shippedOf(s.registry.kind(s.Config, kind))
}

// shippedOf returns deduplicated skills from sources, keeping the first per name.
func shippedOf(sources []Source) []packaged {
	var out []packaged
	seen := map[string]bool{}
	for _, source := range sources {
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

// treeDigest computes the MD5 digest of dir and reports whether every file could be read. An archive computes each folder's digest once.
func treeDigest(tree fs.FS, dir string, runtime bool) (string, bool) {
	if a, ok := tree.(*archive); ok {
		return a.digest(dir, runtime)
	}
	return hashTree(tree, dir, runtime)
}

// hashTree hashes the path and content of every file under dir in tree, in treePaths order, and reports whether every file could be read.
func hashTree(tree fs.FS, dir string, runtime bool) (string, bool) {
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
	return (*witness)(nil).hashed(dir)
}

// pristine reports whether dir matches origin, either directly or including runtime caches from older copies.
func pristine(dir, origin string) bool {
	return (*witness)(nil).pristine(dir, origin)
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
	return fsx.Replace(s.manifestPath(), manifestText(entries), 0o644)
}

// keepManifest writes entries to the manifest unless it is already a regular file holding exactly that text, reporting whether it wrote.
// Leaving an unchanged manifest alone keeps its version, so a sync that changes nothing leaves nothing that looks changed.
func (s *Scope) keepManifest(entries map[string]string) (bool, error) {
	text := manifestText(entries)
	if info, err := os.Lstat(s.manifestPath()); err == nil && info.Mode().IsRegular() {
		if data, err := os.ReadFile(s.manifestPath()); err == nil && bytes.Equal(data, text) {
			return false, nil
		}
	}
	return true, fsx.Replace(s.manifestPath(), text, 0o644)
}

// manifestText lays out manifest entries one name and digest per line, sorted by name.
func manifestText(entries map[string]string) []byte {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		b.WriteString(name)
		b.WriteString(":")
		b.WriteString(entries[name])
		b.WriteString("\n")
	}
	return []byte(b.String())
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
	// Skill folders and category descriptions written, moved, or removed by sync so the locked-skill seal accepts these internal changes
	wrote []string
}

// problem appends a formatted notice to Problems.
func (st *Synced) problem(format string, args ...any) {
	st.Problems = append(st.Problems, fmt.Sprintf(format, args...))
}

// externalIndex returns folder and declared names of skills present in the external directories dirs, noting what it reads in w.
func (s *Scope) externalIndex(dirs []string, w *witness) map[string]bool {
	out := map[string]bool{}
	for _, dir := range dirs {
		for _, skillMD := range w.walked(dir).files {
			out[filepath.Base(filepath.Dir(skillMD))] = true
			out[w.named(skillMD, "")] = true
		}
	}
	delete(out, "")
	return out
}

// Seed runs Sync once per process for the active profile. When the record of the last sync that changed nothing still holds, a sync
// would change nothing again, so it is skipped.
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
	unmoved, err := s.unmoved(ctx)
	if err != nil {
		return err
	}
	if !unmoved {
		if _, err := s.Sync(ctx); err != nil {
			return err
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.synced == nil {
		st.synced = map[string]bool{}
	}
	st.synced[s.Home()] = true
	return nil
}

// Sync synchronizes seeded built-in skills into the profile skills directory while preserving user modifications and deletions. Every
// observation it decides from is noted, and a sync that changes nothing records them, so a later start can tell whether a sync would
// change nothing again.
func (s *Scope) Sync(ctx context.Context) (*Synced, error) {
	w := newWitness()
	result := &Synced{OptedOut: w.exists(s.OptOutMarker())}
	seeded, offered := s.sources()
	if len(seeded) == 0 {
		return result, nil
	}
	if err := os.MkdirAll(s.Dir(), 0o755); err != nil {
		return nil, err
	}
	locked := filepath.Join(s.Dir(), locksFolder, "sync.lock")
	// The lock files are noted before they are taken, so a later start sees any change that could make taking them fail.
	w.reading(s.usageFile() + ".lock")
	w.reading(locked)
	// The lock record's file lock comes first, then the sync lock, the order every writer takes them in.
	ctx, done, err := s.Writing(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		done(append(result.wrote, s.manifestPath(), lockPath(s.Dir()), s.syncedPath(), s.copyingPath())...)
	}()
	_, release, err := hold(ctx, locked)
	if err != nil {
		return nil, err
	}
	defer release()
	// Copies a stopped run left partway are put right before anything reads the skills folder.
	mended, err := s.mend()
	if err != nil {
		return nil, err
	}
	result.wrote = append(result.wrote, mended...)
	external := s.External()
	// The sources are marked before their skills are read, so a source folder that changes during the sync fails to match the mark.
	head, marked := s.head(seeded, offered, external)
	every := shippedOf(seeded)
	shipped := every
	if result.OptedOut {
		shipped = slices.DeleteFunc(slices.Clone(every), func(p packaged) bool { return !Essential(p.name) })
	}
	result.Total = len(shipped)
	w.reading(s.suppressedFile())
	suppressed, err := s.Suppressed()
	if err != nil {
		return nil, err
	}
	externals := s.externalIndex(external, w)
	w.reading(s.manifestPath())
	manifest, err := s.manifest()
	if err != nil {
		return nil, err
	}
	var index map[string][]string
	var hubPaths map[string]bool
	// Copies are planned while deciding and made together in one batch once a round of decisions is in. A skill whose folder holds, or
	// lies in, a folder this round copies to is decided in the next round, once that copy is in place, so it sees the folder as a sync
	// copying one skill after another would. Without nested skills a sync is one round.
	rewrote := false
	// Set once a failed copy could not be taken out again, which keeps the list of copies for mend from then on.
	untidy := false
	// The last round, which may have no skill to decide, cleans the manifest and copies category descriptions.
	for pending, last := shipped, false; !last; {
		var plans []planned
		var held []packaged
		for _, p := range pending {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if suppressed[p.name] && !Essential(p.name) {
				result.Suppressed = append(result.Suppressed, p.name)
				continue
			}
			dest := filepath.Join(s.Dir(), filepath.FromSlash(p.dir))
			if slices.ContainsFunc(plans, func(pl planned) bool { return fsx.Within(dest, pl.dest) || fsx.Within(pl.dest, dest) }) {
				held = append(held, p)
				continue
			}
			digest := treeHash(p.tree, p.dir, false)
			if recoverBackup(dest, w) {
				result.wrote = append(result.wrote, dest)
			}
			if _, tracked := manifest[p.name]; tracked && !w.exists(dest) {
				if index == nil {
					index, hubPaths = s.installedByName(w), s.hubPaths(w)
				}
				if s.follow(result, manifest, index, hubPaths, p.name, dest, w) {
					result.Relocated = append(result.Relocated, p.name)
				}
			}
			_, tracked := manifest[p.name]
			switch {
			case externals[p.name]:
				if err := s.deferTo(result, manifest, p.name, dest, digest, w); err != nil {
					return nil, err
				}
			case !tracked:
				if pl := s.install(result, manifest, p, dest, digest, w); pl != nil {
					plans = append(plans, *pl)
				}
			case w.exists(dest):
				if pl := s.refresh(result, manifest, p, dest, digest, w); pl != nil {
					plans = append(plans, *pl)
				}
			default:
				result.Skipped++
			}
		}
		last = len(held) == 0
		if last {
			// Clean drops entries only for names no source ships, and every skill folder a copy of this round brings declares a shipped
			// name, so the copies still to land cannot change what it finds.
			if !result.OptedOut {
				s.clean(result, manifest, shipped, w)
			}
			for _, pl := range s.describeCategories(seeded, shipped, result.OptedOut, w) {
				// A description inside a skill being copied comes with that skill.
				if !slices.ContainsFunc(plans, func(o planned) bool { return fsx.Within(pl.dest, o.dest) }) {
					plans = append(plans, pl)
				}
			}
		}
		tidy, err := s.land(ctx, result, manifest, plans)
		if err != nil {
			return nil, err
		}
		untidy = untidy || !tidy
		kept, err := s.keepManifest(manifest)
		if err != nil {
			return nil, err
		}
		rewrote = rewrote || kept
		// The manifest on the disk vouches for every copy of the round, so the list of copies under way goes, unless a failed copy of
		// this or an earlier round could not be taken out and mend has to finish that.
		if len(plans) > 0 && !untidy {
			s.endCopying()
		}
		pending = held
	}
	backfilled, err := s.backfill(result, offered, s.bundledFolders(every, manifest), w)
	if err != nil {
		return nil, err
	}
	result.Backfilled = backfilled
	quiet := len(result.wrote) == 0 && !rewrote && len(backfilled) == 0
	s.keepSynced(lastSync{head: head, shipped: len(shipped), seen: w}, quiet && marked && w.whole)
	s.registry.Forget()
	return result, nil
}

// installedByName maps declared skill names in Dir to their directory paths, noting what it reads in w.
func (s *Scope) installedByName(w *witness) map[string][]string {
	out := map[string][]string{}
	for _, skillMD := range w.walked(s.Dir()).files {
		dir := filepath.Dir(skillMD)
		name := w.named(skillMD, filepath.Base(dir))
		out[name] = append(out[name], dir)
	}
	return out
}

// hubPaths returns relative install paths from .hub/lock.json without surrounding slashes, noting what it reads in w.
func (s *Scope) hubPaths(w *witness) map[string]bool {
	out := map[string]bool{}
	w.reading(lockPath(s.Dir()))
	lock, err := ReadLock(s.Dir())
	if err != nil {
		w.lockRead(err)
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

// follow moves an unmodified seeded skill from a previous location to dest if its source path moved, noting what it reads in w.
func (s *Scope) follow(result *Synced, manifest map[string]string, index map[string][]string, hubPaths map[string]bool, name, dest string,
	w *witness) bool {
	origin := manifest[name]
	if origin == "" {
		return false
	}
	destRel, _ := s.rel(dest)
	for _, dir := range index[name] {
		rel, ok := s.rel(dir)
		if dir == dest || !w.isDir(dir) || !ok || hubPaths[rel] {
			continue
		}
		if !w.pristine(dir, origin) {
			result.problem("%s moved to %s, but your edited copy in %s stays in place and is not updated. /skills reset %s --restore puts "+
				"the shipped copy at the new location.", name, destRel, rel, name)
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

// recoverBackup restores an orphaned .bak directory left behind by an interrupted update, reporting whether it moved one and noting
// what it reads in w.
func recoverBackup(dest string, w *witness) bool {
	if orphan := backupOf(dest); w.exists(orphan) && !w.exists(dest) {
		move(orphan, dest)
		return true
	}
	return false
}

// deferTo removes an unmodified bundled copy when an external directory provides the same skill, noting what it reads in w.
func (s *Scope) deferTo(result *Synced, manifest map[string]string, name, dest, digest string, w *witness) error {
	result.Deferred = append(result.Deferred, name)
	result.Skipped++
	if w.exists(dest) && w.hashed(dest) == digest {
		result.wrote = append(result.wrote, dest)
		if err := s.removeTree(dest); err != nil {
			return err
		}
		delete(manifest, name)
	}
	return nil
}

// install plans copying a new built-in skill to dest unless a user skill already occupies that path, noting what it reads in w.
func (s *Scope) install(result *Synced, manifest map[string]string, p packaged, dest, digest string, w *witness) *planned {
	if w.exists(dest) {
		result.Skipped++
		if w.hashed(dest) == digest {
			manifest[p.name] = digest
		} else {
			result.problem("%s is a new built-in skill, but you already have a skill with that name, so yours stays. /skills reset %s "+
				"--restore replaces yours with the built-in skill.", p.name, p.name)
		}
		return nil
	}
	return &planned{p: p, dest: dest, digest: digest}
}

// refresh plans updating an unmodified tracked built-in skill when the shipped version changes, noting what it reads in w.
func (s *Scope) refresh(result *Synced, manifest map[string]string, p packaged, dest, digest string, w *witness) *planned {
	origin := manifest[p.name]
	if origin != "" && digest == origin {
		result.Skipped++
		return nil
	}
	if origin == "" {
		manifest[p.name] = w.hashed(dest)
		result.Skipped++
		return nil
	}
	if !w.pristine(dest, origin) {
		result.Modified = append(result.Modified, p.name)
		return nil
	}
	return &planned{p: p, dest: dest, digest: digest, origin: origin}
}

// planned is a copy a sync decided on and makes once every decision is in, so all of them reach the disk together.
type planned struct {
	p            packaged
	dest, digest string
	// Manifest digest of the pristine copy an update replaces, empty for a new skill
	origin string
	// Source files and path of a category description, set instead of p
	files fs.FS
	file  string
}

// stagedCopy is a copy land staged, with what taking it out again needs.
type stagedCopy struct {
	planned
	// Backup of the copy an update replaces, which goes back in place when the update is taken out
	aside string
	// True when the copy made dest, which taking it out removes whole
	own bool
	// Folders between Dir and dest the copy made, nearest first, which taking it out removes once they are empty
	made []string
}

// land makes the planned copies as one batch. The list of them reaches the disk before the first is written, every copied file reaches
// the disk before the manifest names its skill, and an update's backup of the previous copy is removed only once the new copy is on the
// disk. A category description already in place by the time it lands is left as it is and kept off the list. A copy that fails is
// taken out again, an update put back from its backup, and its problem reported while the others land. When the batch cannot reach the
// disk, every copy is taken out again, newest first, so the skills folder holds what it held before, and land returns the error with
// whatever could not be taken out. The list stays on the disk then for mend at the next sync, which finds nothing to change when every
// copy came out. land reports whether every copy that failed came out cleanly, so the list can go once the manifest is written.
func (s *Scope) land(ctx context.Context, result *Synced, manifest map[string]string, plans []planned) (bool, error) {
	plans = slices.DeleteFunc(slices.Clone(plans), func(pl planned) bool { return pl.file != "" && fsx.Lexists(pl.dest) })
	if len(plans) == 0 {
		return true, nil
	}
	// A list an earlier round of this sync kept, because a copy that failed there could not be taken out, stays with this round's.
	list := s.copies()
	for _, pl := range plans {
		rel, _ := s.rel(pl.dest)
		if pl.file != "" {
			list = append(list, copying{Kind: copyingDescription, Path: rel})
			continue
		}
		list = append(list, copying{Kind: copyingSkill, Name: pl.p.name, Path: rel, Digest: pl.digest, Origin: pl.origin})
	}
	if err := s.startCopying(list); err != nil {
		return false, err
	}
	b := fsx.NewBatch(s.Dir())
	var landed []stagedCopy
	tidy := true
	// failed takes a copy that could not be staged out of the batch and out of the skills folder again, keeping the list for mend when
	// that fails too, and says what went wrong.
	failed := func(l stagedCopy, err error) string {
		b.Drop(l.dest)
		said := pathError(err)
		if out := s.takeOut(l); out != nil {
			tidy = false
			said += ", and undoing it failed too, so the next sync finishes that: " + pathError(out)
		}
		return said
	}
	for _, pl := range plans {
		result.wrote = append(result.wrote, pl.dest)
		l := stagedCopy{planned: pl, made: s.missingFolders(pl.dest)}
		if pl.file != "" {
			err := os.MkdirAll(filepath.Dir(pl.dest), 0o755)
			if err == nil {
				err = copyFile(pl.files, pl.file, pl.dest, b)
			}
			if err != nil {
				rel, _ := s.rel(pl.dest)
				result.problem("%s could not be copied: %s.", rel, failed(l, err))
				continue
			}
			landed = append(landed, l)
			continue
		}
		if pl.origin == "" {
			made, err := copyTree(pl.p.tree, pl.p.dir, pl.dest, false, false, b)
			l.own = made
			if err != nil {
				result.problem("%s could not be copied: %s.", pl.p.name, failed(l, err))
				continue
			}
			landed = append(landed, l)
			continue
		}
		aside, err := s.setAside(pl.dest)
		if err != nil {
			result.problem("%s could not be updated: %s.", pl.p.name, pathError(err))
			continue
		}
		l.aside = aside
		result.wrote = append(result.wrote, aside)
		if _, err := copyTree(pl.p.tree, pl.p.dir, pl.dest, false, false, b); err != nil {
			result.problem("%s could not be updated: %s.", pl.p.name, failed(l, err))
			continue
		}
		landed = append(landed, l)
	}
	if err := b.Commit(ctx); err != nil {
		errs := []error{err}
		for _, l := range slices.Backward(landed) {
			if out := s.takeOut(l); out != nil {
				errs = append(errs, out)
			}
		}
		return false, errors.Join(errs...)
	}
	for _, l := range landed {
		if l.file != "" {
			continue
		}
		manifest[l.p.name] = l.digest
		if l.origin == "" {
			result.Copied = append(result.Copied, l.p.name)
			continue
		}
		result.Updated = append(result.Updated, l.p.name)
		if err := s.removeTree(l.aside); err != nil {
			result.problem("%s was updated, but its previous copy in %s could not be removed: %s.", l.p.name, l.aside, pathError(err))
		}
	}
	return tidy, nil
}

// missingFolders lists the folders between Dir and p that do not exist yet, nearest to p first.
func (s *Scope) missingFolders(p string) []string {
	root := s.Dir()
	var out []string
	for d := filepath.Dir(p); d != root && fsx.Within(d, root) && !fsx.Lexists(d); d = filepath.Dir(d) {
		out = append(out, d)
	}
	return out
}

// takeOut removes a copy land staged or placed and puts back what it replaced: an update's backup returns to dest, a folder the copy
// made is removed whole, and a category description is removed. Folders made above dest go once they are empty.
func (s *Scope) takeOut(l stagedCopy) error {
	switch {
	case l.aside != "":
		if err := s.putBack(l.dest, l.aside); err != nil {
			return err
		}
	case l.own:
		if fsx.Lexists(l.dest) {
			if err := s.removeTree(l.dest); err != nil {
				return err
			}
		}
	case l.file != "":
		if err := os.Remove(l.dest); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for _, d := range l.made {
		info, err := os.Lstat(d)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() || os.Remove(d) != nil {
			break
		}
	}
	return nil
}

// setAside moves dest to its backup path, removing a backup left from before, and returns the backup path.
func (s *Scope) setAside(dest string) (string, error) {
	aside := backupOf(dest)
	if fsx.Exists(aside) {
		if err := s.removeTree(aside); err != nil {
			return "", err
		}
	}
	return aside, os.Rename(dest, aside)
}

// putBack removes whatever a copy left at dest and moves its backup back in place.
func (s *Scope) putBack(dest, aside string) error {
	if fsx.Lexists(dest) {
		if err := s.removeTree(dest); err != nil {
			return err
		}
	}
	return os.Rename(aside, dest)
}

// clean drops manifest entries for removed built-in skills that are neither on disk nor archived, noting what it reads in w.
func (s *Scope) clean(result *Synced, manifest map[string]string, shipped []packaged, w *witness) {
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
	for name := range s.installedByName(w) {
		present[name] = true
	}
	w.reading(s.ArchiveDir())
	entries, err := os.ReadDir(s.ArchiveDir())
	if err == nil {
		for _, entry := range entries {
			if w.isDir(filepath.Join(s.ArchiveDir(), entry.Name())) {
				present[entry.Name()] = true
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		w.failed()
	}
	for _, name := range gone {
		if !present[name] {
			result.Cleaned = append(result.Cleaned, name)
			delete(manifest, name)
		}
	}
}

// describeCategories plans copying missing DESCRIPTION.md files for shipped skill categories from the seeded sources, noting what it
// reads in w.
func (s *Scope) describeCategories(seeded []Source, shipped []packaged, essential bool, w *witness) []planned {
	var only map[string]bool
	if essential {
		only = map[string]bool{}
		for _, p := range shipped {
			only[path.Dir(p.dir)] = true
		}
	}
	var out []planned
	for _, source := range seeded {
		for _, p := range treePaths(source.Files, ".") {
			if path.Base(p) != "DESCRIPTION.md" || only != nil && !only[path.Dir(p)] {
				continue
			}
			dest := filepath.Join(s.Dir(), filepath.FromSlash(p))
			// The first source that ships a description copies it, as each later one finds it in place.
			if w.exists(dest) || slices.ContainsFunc(out, func(o planned) bool { return o.dest == dest }) {
				continue
			}
			out = append(out, planned{dest: dest, files: source.Files, file: p})
		}
	}
	return out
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
	return offersOf(s.registry.kind(s.Config, Offered))
}

// offersOf returns skills from the offered sources in path order, excluding unsafe paths.
func offersOf(sources []Source) []offered {
	var out []offered
	for _, source := range sources {
		for _, t := range treeSkillsOf(source) {
			if t.dir == "." || strings.HasPrefix(t.dir, "/") || traversal(t.dir) {
				continue
			}
			out = append(out, offered{packaged: packaged{name: t.name, dir: t.dir, tree: source.Files, source: source}, installPath: t.dir})
		}
	}
	return out
}

// bundledFolders returns the folders of the seeded skills the manifest tracks. The sync keeps each one as a built-in skill, so backfill
// never records one as an installed optional skill, which would leave the folder to two owners.
func (s *Scope) bundledFolders(seeded []packaged, manifest map[string]string) map[string]bool {
	out := map[string]bool{}
	for _, p := range seeded {
		if _, tracked := manifest[p.name]; tracked {
			out[filepath.Join(s.Dir(), filepath.FromSlash(p.dir))] = true
		}
	}
	return out
}

// backfill records matching hand-installed official optional skills from the offered sources in .hub/lock.json, noting what it reads in
// w. Only a loose folder is ever recorded, so when the profile holds none the offered sources are never opened, and an archive among them
// is never decoded. bundled holds the folders of tracked built-in skills.
func (s *Scope) backfill(result *Synced, sources []Source, bundled map[string]bool, w *witness) ([]string, error) {
	if len(sources) == 0 {
		return []string{}, nil
	}
	w.reading(lockPath(s.Dir()))
	lock, err := ReadLock(s.Dir())
	w.lockRead(err)
	if err != nil {
		// An unreadable lock matters only when some skill is offered, which only the sources tell.
		if len(offersOf(sources)) == 0 {
			return []string{}, nil
		}
		if result != nil {
			result.problem("%s The optional skills were not checked.", strs.Full(err.Error()))
			return []string{}, nil
		}
		return nil, err
	}
	recorded := map[string]bool{}
	for _, entry := range lock.Installed {
		if entry != nil {
			recorded[entry.InstallPath] = true
		}
	}
	walked := w.walked(s.Dir())
	loose := s.loose(walked, recorded, bundled)
	if len(loose) == 0 {
		return []string{}, nil
	}
	backfilled := []string{}
	var byFolder map[string][]string
	for _, o := range offersOf(sources) {
		lockName := path.Base(o.dir)
		if lock.Installed[lockName] != nil || recorded[o.installPath] {
			continue
		}
		install := o.installPath
		dest := filepath.Join(s.Dir(), filepath.FromSlash(install))
		if !w.isDir(dest) {
			if byFolder == nil {
				byFolder = s.foldersByName(walked)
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
		if recorded[install] {
			continue
		}
		folder := looseAs(dest, loose)
		if folder == "" || w.hashed(dest) != treeHash(o.tree, o.dir, false) {
			continue
		}
		stamp := now()
		lock.Installed[lockName] = &Installed{
			Source: "official", Identifier: "official/" + install, Trust: "builtin", Verdict: "backfilled", ContentHash: ContentHash(dest),
			InstallPath: install, Files: treeFiles(os.DirFS(dest), "."), Metadata: map[string]any{"backfilled_from": "optional-skills"},
			InstalledAt: stamp, UpdatedAt: stamp,
		}
		recorded[install] = true
		// A folder is recorded once, whichever path an offer reaches it by.
		delete(loose, folder)
		backfilled = append(backfilled, lockName)
	}
	if len(backfilled) > 0 {
		if err := WriteLock(s.Dir(), lock); err != nil {
			return nil, err
		}
	}
	return backfilled, nil
}

// loose returns the skill folders backfill may record: every folder of walked holding a SKILL.md, less the folders of tracked built-in
// skills in bundled and the folders whose install path the hub lock records. Each install path is compared the way backfill compares an
// offer's, as the folder's slash path below Dir.
func (s *Scope) loose(walked folderWalk, recorded, bundled map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, skillMD := range walked.files {
		dir := filepath.Dir(skillMD)
		if bundled[dir] {
			continue
		}
		if rel, ok := s.rel(dir); ok && recorded[rel] {
			continue
		}
		out[dir] = true
	}
	return out
}

// looseAs returns the loose folder dest is, by path or else as the same folder reached another way, such as through a link or by a name
// differing only in case where the filesystem ignores case. It returns "" when dest is none of them.
func looseAs(dest string, loose map[string]bool) string {
	if loose[dest] {
		return dest
	}
	info, err := os.Stat(dest)
	if err != nil {
		return ""
	}
	for _, dir := range slices.Sorted(maps.Keys(loose)) {
		if other, err := os.Stat(dir); err == nil && os.SameFile(info, other) {
			return dir
		}
	}
	return ""
}

// foldersByName maps directory base names to the skill paths of walked strictly inside Dir. Each skill folder's resolved path comes from
// the walk, which resolved only the links on the way.
func (s *Scope) foldersByName(walked folderWalk) map[string][]string {
	out := map[string][]string{}
	reals := make(map[string]string, len(walked.folders))
	for _, f := range walked.folders {
		reals[f.path] = f.real
	}
	for _, skillMD := range walked.files {
		if dir := filepath.Dir(skillMD); fsx.Within(reals[dir], walked.root) {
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
	wrote := []string{lockPath(s.Dir()), s.copyingPath()}
	defer func() { done(wrote...) }()
	// Copies a stopped run left partway are put right first, so the list of copies below holds only this repair's.
	mended, err := s.mend()
	wrote = append(wrote, mended...)
	if err != nil {
		return nil, err
	}
	// The folders of tracked built-in skills stay the sync's, as in a sync, so a manifest that cannot be read stops the repair before it
	// changes anything, as it stops a sync.
	manifest, err := s.manifest()
	if err != nil {
		return nil, err
	}
	backupRoot := filepath.Join(s.Dir(), restoreFolder, "official-optional-"+time.Now().UTC().Format("20060102-150405"))
	var restoring []offered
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
				restoring = append(restoring, o)
			}
		}
	}
	if err := s.restoreOptional(result, restoring); err != nil {
		return nil, err
	}
	backfilled, err := s.backfill(nil, s.registry.kind(s.Config, Offered), s.bundledFolders(s.shipped(Seeded), manifest), nil)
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

// restoreOptional copies clean official copies of the offered skills into their install paths as one batch. The list of copies reaches
// the disk before the first is written and goes once every copy is on the disk, where the hub lock then records each by its content.
// A copy that fails is taken out again and its error returned, after the copies before it are on the disk.
func (s *Scope) restoreOptional(result *Repaired, restoring []offered) error {
	if len(restoring) == 0 {
		return nil
	}
	list := make([]copying, 0, len(restoring))
	for _, o := range restoring {
		list = append(list, copying{Kind: copyingOptional, Path: o.installPath, Digest: treeHash(o.tree, o.dir, false)})
	}
	if err := s.startCopying(list); err != nil {
		return err
	}
	b := fsx.NewBatch(s.Dir())
	var failed error
	for _, o := range restoring {
		dest := filepath.Join(s.Dir(), filepath.FromSlash(o.installPath))
		made, err := copyTree(o.tree, o.dir, dest, false, false, b)
		if err != nil {
			b.Drop(dest)
			if made {
				s.removeTree(dest)
			}
			failed = err
			break
		}
		result.Restored = append(result.Restored, path.Base(o.dir))
	}
	if err := b.Commit(context.Background()); err != nil {
		return err
	}
	s.endCopying()
	return failed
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
		return "", nil, fmt.Errorf("%s is not a built-in skill. /skills update and /skills uninstall manage hub skills.", name)
	}
	deleted := false
	if restore {
		if !shipped {
			return "", nil, fmt.Errorf("%s is no longer a built-in skill, so its copy stays unchanged.", name)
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
	if strings.Contains(ident, "/") && !strings.HasPrefix(lowered, "lotekrelay/icebath/pkg/skills/bundled/") && !strings.HasPrefix(lowered, "skills-sh/lotekrelay/icebath/") {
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
		return Ensured{Action: "hub_shadowed", Message: fmt.Sprintf("%s is a built-in skill, but a hub skill with the same name shadows it. Remove the hub skill with /skills uninstall %s to restore the built-in version.", name, name)}, nil
	}
	dest := filepath.Join(s.Dir(), filepath.FromSlash(p.dir))
	skillMD := filepath.Join(dest, "SKILL.md")
	if dirs := s.installedByName(nil)[name]; len(dirs) > 0 {
		return Ensured{Action: "present", Path: dirs[0]}, nil
	}
	if s.externalIndex(s.External(), nil)[name] {
		return Ensured{Action: "present"}, nil
	}
	refuse := func(reason string) (Ensured, error) {
		return Ensured{}, fmt.Errorf("Failed to copy built-in skill %s to %s: %s.", name, dest, strings.TrimSuffix(reason, "."))
	}
	ctx, done, err := s.Writing(ctx)
	if err != nil {
		return Ensured{}, err
	}
	touched := []string{dest, s.manifestPath(), s.copyingPath()}
	defer func() { done(touched...) }()
	// Copies a stopped run left partway are put right before the folder is looked at, so the list of copies below holds only this one.
	mended, err := s.mend()
	touched = append(touched, mended...)
	if err != nil {
		return Ensured{}, err
	}
	for at := dest; fsx.Within(at, s.Dir()) && at != filepath.Clean(s.Dir()); at = filepath.Dir(at) {
		if redirect(at) {
			return refuse("destination traverses a symlink")
		}
	}
	if fsx.Lexists(skillMD) {
		return refuse("directory already contains another SKILL.md")
	}
	into := fsx.Exists(dest)
	if into {
		linked := false
		filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
			linked = linked || err == nil && redirect(p)
			return nil
		})
		if linked {
			return refuse("existing directory contains a symlink")
		}
	}
	manifest, err := s.manifest()
	if err != nil {
		return Ensured{}, err
	}
	digest := treeHash(p.tree, p.dir, false)
	rel, _ := s.rel(dest)
	record := copying{Kind: copyingSkill, Name: name, Path: rel, Digest: digest, Origin: manifest[name], Into: into}
	if into {
		for _, file := range treeFiles(p.tree, p.dir) {
			if !fsx.Lexists(filepath.Join(dest, filepath.FromSlash(file))) {
				record.Files = append(record.Files, file)
			}
		}
	}
	if err := s.startCopying([]copying{record}); err != nil {
		return Ensured{}, err
	}
	// Every copied file is on the disk before the manifest names the skill, and a copy that fails or never reaches the disk leaves the
	// list of copies for mend.
	b := fsx.NewBatch(s.Dir())
	if _, err := copyTree(p.tree, p.dir, dest, true, true, b); err != nil {
		// Nothing staged reached its place, so a folder that held other files keeps just those files, and one this copy made goes again.
		b.Drop("")
		if into || s.removeTree(dest) == nil {
			s.endCopying()
		}
		return refuse(pathError(err))
	}
	if err := b.Commit(ctx); err != nil {
		return refuse(pathError(err))
	}
	manifest[name] = digest
	if err := s.writeManifest(manifest); err != nil {
		return Ensured{}, err
	}
	s.endCopying()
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
