package backup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Restoring configures which parts of a backup to restore and confirmation flags.
type Restoring struct {
	// Profiles selects specific profiles to restore; empty restores all profiles in the backup.
	Profiles []string
	// Alone skips shared data and external paths.
	Alone bool
	// Common restores only shared data and external paths, skipping profile directories.
	Common bool
	// As restores a single selected profile under a new or existing target profile name.
	As string
	// Trust confirms restoring an unsigned backup or one signed by another installation.
	Trust bool
	// Others permits overwriting files while windows of other clients have the target profiles open.
	Others bool
	// Window is the window that asked for the restore, which the count of other windows that have the target profiles open leaves out.
	Window string
}

// Outcome summarizes the result of a restore operation.
type Outcome struct {
	Manifest *Manifest
	Signer   Signer
	// Scope identifies the restored profiles and shared data.
	Scope Scope
	// Written is the number of files successfully restored.
	Written int
	// Kept lists the members the restore did not write as the backup holds them: local files it left as they were, and links it
	// replaced with a copy or a junction.
	Kept []KeptFile
	// Failed lists the members that failed to restore, one line each, as Shown makes them.
	Failed []string
	// Undo is the pre-restore snapshot ID created before modifying files.
	Undo string
	// Fewer lists warnings for databases with decreased record counts after restore.
	Fewer []string
	// Windows counts the windows of other clients that have the target profiles open, which kept the restore from writing anything
	// until Others is set.
	Windows int
	// Parked lists files from outside the icebath folder that the restore staged under restored-outside instead of putting in place.
	Parked []Parked
}

// KeptFile is a member a restore did not write as the backup holds it.
type KeptFile struct {
	// Member is the member's name in the backup, as the archive gives it: Shown makes it safe to show.
	Member string
	// How is what the restore did instead: KeptLocal, KeptCopy or KeptJunction.
	How string
}

// What a restore did with a member it did not write as the backup holds it, the values of KeptFile.How.
const (
	// KeptLocal leaves the file on this computer as it was: it is one this computer keeps as its own (a lock, a key of this
	// installation, a file no backup carries).
	KeptLocal = "local"
	// KeptCopy replaces a link that cannot be made on this computer with a copy of the file it leads to.
	KeptCopy = "copy"
	// KeptJunction replaces a link to a folder that cannot be made on this computer with a folder junction.
	KeptJunction = "junction"
)

// Parked is a file from outside the icebath folder that a restore staged instead of writing to its path on this computer.
type Parked struct {
	// Path is where the file belongs on this computer, mapped from where it was when the backup was made.
	Path string
	// Staged is where the restore wrote the file instead, under restored-outside in the icebath folder.
	Staged string
	// Reason says why the file was not put in place and what to do to place it.
	Reason string
}

// parkedPart is the folder in the icebath folder where a restore stages files from outside it that it does not put in place.
const parkedPart = "restored-outside"

// Staging heads the list of n files from outside the icebath folder that a restore staged instead of putting in place.
func Staging(n int) string {
	them := "them"
	if n == 1 {
		them = "it"
	}
	return "Staged " + strs.Count(n, "file") + " from outside the icebath folder instead of putting " + them + " in place. To place a " +
		"staged file by hand, move it to its path:"
}

// Staged describes one file a restore staged at staged instead of writing it to path, with the reason that says how to place it, as one
// line Shown makes safe to show: the archive chose both paths.
func Staged(path, staged, reason string) string {
	return Shown(path + " is staged at " + staged + ". " + strs.Sentence(reason))
}

// UntrustedError indicates a backup requires explicit user confirmation because it is unsigned
// or signed by an untrusted installation.
type UntrustedError struct {
	Signer Signer
	Key    string
}

func (e *UntrustedError) Error() string {
	if e.Signer == Unsigned {
		return "This backup is not signed, so its origin and integrity cannot be verified. Restore it only if you trust its source, " +
			"and confirm to continue."
	}
	return "This backup was signed by another installation (key " + Shown(e.Key) + "). Restore it only if you created it there, and " +
		"confirm to continue. Add the key to /settings " + backupconfig.Trusted + " to restore without asking."
}

// Floorer prevents monotonic sequence numbers or process epochs in restored databases from moving backward.
type Floorer interface {
	// Floor advances sequence counters in the staged database copy to match or exceed live,
	// returning true if staged was modified. Any error aborts the restore without touching live.
	Floor(ctx context.Context, cfg *config.Config, at Kept, staged, live string) (bool, error)
}

// Tallier counts multiple record types in a database so restores can report decreased counts.
type Tallier interface {
	// Tally returns ordered record counts for the database at path, or false if uncountable.
	Tally(ctx context.Context, at Kept, path string) ([]Tally, bool)
}

// Tally holds the count and plural label for one record category in a database.
type Tally struct {
	N    int64
	What string
}

// restoreWait bounds how long SQLite restore waits for active database connections.
const restoreWait = 30 * time.Second

// writing pairs a manifest entry with its resolved destination path on disk.
type writing struct {
	entry Entry
	at    string
	// part is the destination root directory used to confine untrusted relative symlinks.
	part string
	// profile is the target profile name on this host, or empty for shared/external entries.
	profile string
	// own holds classification rules for part so symlink indirection cannot overwrite Never files.
	own *part
	// every lists all backup parts on this machine so rules still apply when a symlink or junction escapes part.
	every []*part
	// park describes an external file's target path and staging reason, or nil when writing directly.
	park *Parked
	// held is the store a Holder keeps whole that the file is put back into, or nil.
	held *group
}

// keeps reports whether the resolved destination path is a protected local file.
// Paths inside folder use w.own's rules. Paths that escape folder through a symlink or junction
// use the deepest enclosing part in w.every so protected files are never overwritten indirectly.
func (w writing) keeps(folder, path string) bool {
	if rel, err := filepath.Rel(folder, path); err == nil && filepath.IsLocal(rel) {
		return rel != "." && keepsOwn(w.own, filepath.ToSlash(rel), w.entry.Size, path)
	}
	var holder *part
	held := ""
	for _, other := range w.every {
		if dir := fsx.Resolved(other.dir); fsx.Below(path, dir) && len(dir) > len(held) {
			holder, held = other, dir
		}
	}
	if holder == nil {
		return keepsOwn(nil, filepath.Base(path), w.entry.Size, path)
	}
	rel, err := filepath.Rel(held, path)
	return err == nil && keepsOwn(holder, filepath.ToSlash(rel), w.entry.Size, path)
}

// Restore verifies the backup at path, takes a pre-restore snapshot, restores matching members
// while holding profile and backup locks, and signals sibling processes to reload.
func (b *Backup) Restore(ctx context.Context, path string, r Restoring, progress Progress) (Outcome, error) {
	what := "Restore"
	if fsx.IsDir(path) {
		what = "Snapshot restore"
	}
	if err := b.config.FileTooling(what); err != nil {
		return Outcome{}, err
	}
	if progress == nil {
		progress = quiet
	}
	var out Outcome
	err := b.exclusive(ctx, busyWait, func() error {
		var err error
		out, err = b.restore(ctx, path, r, progress)
		return err
	})
	return out, err
}

// restore performs backup verification and restoration while holding the backup lock.
func (b *Backup) restore(ctx context.Context, path string, r Restoring, progress Progress) (Outcome, error) {
	src, err := openSource(path)
	if err != nil {
		return Outcome{}, err
	}
	defer src.close()
	m, signer, err := b.read(src)
	if err != nil {
		return Outcome{}, err
	}
	out := Outcome{Manifest: m, Signer: signer}
	switch {
	case signer == Forged:
		return out, errors.New("Invalid backup signature: manifest changed after signing, so nothing was restored.")
	case signer < Trusted && !r.Trust:
		return out, &UntrustedError{Signer: signer, Key: m.Key}
	}
	writes, kept, scope, err := b.writings(m, r, signer)
	if err != nil {
		return out, err
	}
	out.Scope, out.Kept = scope, kept
	if len(writes) == 0 {
		return out, errors.New("The backup contains none of the requested parts, so nothing was restored.")
	}
	// Verify every member checksum and database integrity before modifying any files.
	progress("Checking backup...", 0, len(writes))
	checked := make([]Entry, len(writes))
	for i, w := range writes {
		checked[i] = w.entry
	}
	scratch, err := b.scratch(checked)
	if err != nil {
		return out, err
	}
	defer os.RemoveAll(scratch)
	var damaged []string
	for i, w := range writes {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		progress("", i, len(writes))
		if problem := b.checkFor(ctx, src, w.entry, w.profile, scratch); problem != "" {
			damaged = append(damaged, problem)
		}
	}
	if len(damaged) > 0 {
		return out, errors.New("The backup is damaged, so nothing was restored. " + problems(damaged))
	}
	if short := room(writes); short != "" {
		return out, errors.New(short)
	}
	held := slices.Clone(scope.Profiles)
	if scope.Shared {
		names, err := b.profileNames()
		if err != nil {
			return out, err
		}
		held = strs.Unique(append(held, names...))
	}
	windows, err := b.hold(held, r.Window, r.Others, func() error {
		return b.putBack(ctx, src, m, writes, scope, progress, &out)
	})
	out.Windows = windows
	return out, err
}

// writings resolves target paths, excluded local files, and affected scope for a restore request.
// External files outside the icebath folder are written directly only when the backup is signed by a trusted key
// and an active feature uses that path. Otherwise they are staged under restored-outside so the rest of the restore succeeds.
func (b *Backup) writings(m *Manifest, r Restoring, signer Signer) ([]writing, []KeptFile, Scope, error) {
	trusted := signer >= Trusted
	held := heldProfiles(m)
	asked := r.Profiles
	switch {
	case r.Common && (r.Alone || !m.Holds(sharedPart)):
		return nil, nil, Scope{}, errors.New("The backup contains no shared data.")
	case r.Common:
		asked = nil
	case len(asked) == 0:
		asked = held
	}
	for _, name := range asked {
		if !slices.Contains(held, name) {
			return nil, nil, Scope{}, fmt.Errorf("Profile %s is not in this backup. Available profiles: %s.", name, strs.Or(held))
		}
	}
	as := strings.TrimSpace(r.As)
	if as != "" {
		if len(asked) != 1 {
			return nil, nil, Scope{}, errors.New("Select a single profile from the backup to restore under a different name.")
		}
		if !config.Named(as) {
			return nil, nil, Scope{}, fmt.Errorf("%q is not a valid profile name. Use lowercase letters, digits, dashes, and underscores.", as)
		}
	}
	target := func(name string) string {
		if as != "" {
			return as
		}
		return name
	}
	scope := Scope{Shared: !r.Alone && m.Holds(sharedPart)}
	for _, name := range asked {
		scope.Profiles = append(scope.Profiles, target(name))
	}
	parts, outside := b.rules(scope)
	every := listed(parts)
	var out []writing
	var kept []KeptFile
	seen := map[string]bool{}
	groups := map[string]*group{}
	for _, e := range m.Members {
		if seen[e.Name] {
			return nil, nil, Scope{}, fmt.Errorf("The backup manifest lists duplicate member %q, so nothing was restored.", e.Name)
		}
		seen[e.Name] = true
		w := writing{entry: e, every: every}
		var rel string
		switch {
		case kindOf(e.Kind) == Never:
			continue
		case strings.HasPrefix(e.Name, sharedPart+"/"):
			if !scope.Shared {
				continue
			}
			rel, w.part, w.own = strings.TrimPrefix(e.Name, sharedPart+"/"), b.root(), parts[sharedPart]
		case strings.HasPrefix(e.Name, profilesPart+"/"):
			name, rest, ok := strings.Cut(strings.TrimPrefix(e.Name, profilesPart+"/"), "/")
			if !ok || !config.Named(name) {
				return nil, nil, Scope{}, fmt.Errorf("Backup member %s names the profile %q, which is not a valid profile name, so nothing "+
					"was restored.", Shown(e.Name), name)
			}
			if !slices.Contains(asked, name) {
				continue
			}
			w.profile = target(name)
			if !config.Named(w.profile) {
				return nil, nil, Scope{}, fmt.Errorf("%q is not a valid profile name to restore into, so nothing was restored.", w.profile)
			}
			rel, w.part, w.own = rest, b.config.ProfileDir(w.profile), parts[profilesPart+"/"+w.profile]
		default:
			at, ok := outsidePath(e.Name)
			if !ok {
				return nil, nil, Scope{}, fmt.Errorf("Backup member %s names no valid path outside the icebath folder, so nothing was "+
					"restored.", Shown(e.Name))
			}
			if r.Alone {
				continue
			}
			own, allowed := b.allowedOutside(outside, at)
			if passing(filepath.Base(at), e.Size) || lockRecord(at) || (allowed && !direct(&w, own, at)) {
				kept = append(kept, KeptFile{Member: e.Name, How: KeptLocal})
				continue
			}
			if !trusted || !allowed {
				// The file is checked and written by the same path as any other member, confined to its staging folder.
				stage := b.parkedDir(m)
				w.at, w.part, w.own = filepath.Join(stage, filepath.FromSlash(e.Name)), stage, nil
				w.park = &Parked{Path: at, Staged: w.at, Reason: parkedWhy(signer, allowed)}
			} else {
				w.held = heldAt(groups, own, own.dir, fsx.Resolved(at))
			}
			out = append(out, w)
			continue
		}
		local := filepath.FromSlash(rel)
		if rel == "" || rel == "." || !filepath.IsLocal(local) {
			return nil, nil, Scope{}, fmt.Errorf("Backup member %s leads outside the folder it belongs in, so nothing was restored.",
				Shown(e.Name))
		}
		if keepsOwn(w.own, rel, e.Size, filepath.Join(w.part, local)) {
			kept = append(kept, KeptFile{Member: e.Name, How: KeptLocal})
			continue
		}
		w.at = filepath.Join(w.part, local)
		w.held = heldAt(groups, w.own, w.part, w.at)
		out = append(out, w)
	}
	return out, kept, scope, nil
}

// heldAt returns the store a Holder keeps whole that the path at is in, from groups, or nil when at is in none: at is in part x, whose
// folder is dir, both named alike (as configured, or with links followed).
func heldAt(groups map[string]*group, x *part, dir, at string) *group {
	rel, err := filepath.Rel(dir, at)
	if err != nil {
		return nil
	}
	var names []string
	if rel != "." {
		names = strings.Split(filepath.ToSlash(rel), "/")
	}
	return groupOf(groups, x, dir, names)
}

// rules loads Never, passing, and external Kept rules for the profiles in scope and all existing profiles
// so restores leave local-only files untouched. It returns all parts by name plus external parts outside the icebath folder.
func (b *Backup) rules(scope Scope) (map[string]*part, []*part) {
	names := slices.Clone(scope.Profiles)
	if existing, err := b.profileNames(); err == nil {
		names = strs.Unique(append(names, existing...))
	}
	parts := map[string]*part{}
	var outside []*part
	for _, p := range b.buildParts(names, true) {
		parts[p.name] = p
		if outer(p.name) {
			outside = append(outside, p)
		}
	}
	return parts, outside
}

// listed returns the parts of byName as a list, in no order.
func listed(byName map[string]*part) []*part {
	out := make([]*part, 0, len(byName))
	for _, p := range byName {
		out = append(out, p)
	}
	return out
}

// outer reports whether name, a part or a member of a backup, lies outside the icebath folder.
func outer(name string) bool {
	return strings.HasPrefix(name, homePart+"/") || strings.HasPrefix(name, rootPart+"/")
}

// direct points w at the path at outside the icebath folder, which own covers, and reports false when at is a local file that a
// restore leaves alone.
func direct(w *writing, own *part, at string) bool {
	clean := fsx.Resolved(at)
	w.at, w.part, w.own = at, own.dir, own
	if clean == own.dir {
		w.part = filepath.Dir(own.dir)
		return true
	}
	rel, err := filepath.Rel(own.dir, clean)
	return err != nil || !keepsOwn(own, filepath.ToSlash(rel), w.entry.Size, clean)
}

// allowedOutside reports whether target falls under a registered non-Never external Kept part.
func (b *Backup) allowedOutside(outside []*part, target string) (*part, bool) {
	cleanTarget := fsx.Resolved(target)
	for _, p := range outside {
		base := fsx.Resolved(p.dir)
		if !fsx.Within(cleanTarget, base) {
			continue
		}
		var names []string
		if cleanTarget != base {
			rel, err := filepath.Rel(base, cleanTarget)
			if err != nil {
				continue
			}
			names = strings.Split(filepath.ToSlash(rel), "/")
		}
		if decided, ok := p.decide(names); ok && decided.kind == Never {
			// If the external root itself is Never with no non-Never parent rule, refuse outright;
			// otherwise return p so keepsOwn preserves the Never subpath cleanly.
			if len(names) == 0 {
				return nil, false
			}
		}
		return p, true
	}
	return nil, false
}

// parkedDir returns the folder where a restore of m stages files from outside the icebath folder, named for the backup's ID when that is
// a plain file name that shows as itself and for the time the backup was made otherwise, since an untrusted manifest chooses its own ID.
func (b *Backup) parkedDir(m *Manifest) string {
	name := m.ID
	if name == "" || name != filepath.Base(name) || !filepath.IsLocal(name) || strings.ContainsAny(name, `/\:`) ||
		strings.HasPrefix(name, ".") || Shown(name) != name {
		name = m.Made.UTC().Format(stamp)
	}
	return filepath.Join(b.root(), parkedPart, name)
}

// parkedWhy says why a file from outside the icebath folder was staged instead of put in place, and what to do to place it, for a
// backup signed as signer and a path that a feature on this computer uses when allowed is true.
func parkedWhy(signer Signer, allowed bool) string {
	switch {
	case !allowed && signer >= Trusted:
		return "No feature uses this path under the restored settings. Move the file there manually, or restore the profile " +
			"that uses this path and run the restore again."
	case !allowed:
		return "No feature uses this path, and the backup is not signed by a trusted key. Move the file into place manually " +
			"if you trust the backup source."
	case signer == Unsigned:
		return "The backup is not signed, so files outside the icebath folder are not moved into place automatically. Move the file " +
			"into place manually if you trust the backup source."
	}
	return "The backup is not signed by a trusted key. Add its key to /settings " + backupconfig.Trusted + " and restore again to place the file " +
		"automatically, or move it there manually."
}

// keepsOwn reports whether rel in part p is a local-only file that restores must neither overwrite nor follow
// through a symlink: an ephemeral file (passing), a Never rule match, or an active/empty stamped lock file at live.
// size is the incoming file size (or the existing file size when checking a symlink target). Larger .lock files
// without a lock stamp are treated as regular data files and restored normally.
func keepsOwn(p *part, rel string, size int64, live string) bool {
	rel = strings.Trim(filepath.ToSlash(rel), "/")
	if rel == "" || rel == "." {
		return false
	}
	names := strings.Split(rel, "/")
	if passing(names[len(names)-1], size) || live != "" && lockRecord(live) {
		return true
	}
	if p == nil {
		return false
	}
	decided, ok := p.decide(names)
	return ok && decided.kind == Never
}

// room checks whether target volumes have sufficient free space for net size growth plus staging the largest file.
func room(writes []writing) string {
	if dir, need, free, short := lacking(writes); short {
		return fmt.Sprintf("Restoring requires %s of free space in %s (%s available). Nothing was restored. Free up space and try again.",
			strs.Size(float64(need)), dir, strs.Size(float64(free)))
	}
	return ""
}

// lacking finds a destination directory on a volume without enough free space for the pending writes plus a
// temporary copy of the largest file. It returns the directory, needed bytes, available bytes, and true if short.
func lacking(writes []writing) (string, int64, int64, bool) {
	type volume struct {
		need, largest int64
	}
	volumes := map[string]*volume{}
	for _, w := range writes {
		dir := existing(filepath.Dir(w.at))
		v := volumes[dir]
		if v == nil {
			v = &volume{}
			volumes[dir] = v
		}
		size := w.entry.Size
		v.largest = max(v.largest, size)
		if info, err := os.Stat(w.at); err == nil && info.Mode().IsRegular() {
			size -= min(size, info.Size())
		}
		v.need += size
	}
	for dir, v := range volumes {
		free, _, ok := fsx.Disk(dir)
		if ok && v.need+v.largest > free {
			return dir, v.need + v.largest, free, true
		}
	}
	return "", 0, 0, false
}

// existing walks up from dir until an existing directory is found.
func existing(dir string) string {
	for {
		if fsx.IsDir(dir) {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			return dir
		}
		dir = up
	}
}

// putting tracks shared state during a restore: the pre-restore undo snapshot and post-restore database counts.
type putting struct {
	// undo is the snapshot directory path; manifest is nil if missing or unreadable.
	undo     string
	manifest *Manifest
	// after maps database member names to record counts captured from the restored copy.
	after map[string][]Tally
	// Links replaced with a copy or a junction because symbolic links cannot be made here, for Outcome.Kept.
	stood []KeptFile
}

// putBack creates a pre-restore snapshot, releases open handles, writes all members, and notifies processes to reload.
func (b *Backup) putBack(ctx context.Context, src source, m *Manifest, writes []writing, scope Scope, progress Progress, out *Outcome) error {
	// Each store a Holder keeps whole is held from before the first of its files is put in place until the last one is settled. A store
	// the pre-restore snapshot copies is held from before that copy, so the snapshot holds the store exactly as the restore replaces it,
	// as a database's copy in it is taken again under the database's lock (retake).
	held := holdsFor(ctx, writes)
	defer held.close()
	prior := map[string]string{}
	for _, w := range writes {
		if w.held != nil && kindOf(w.entry.Kind) != Data {
			held.take(w)
		}
	}
	for g := range held.released {
		prior[g.key] = ""
	}
	for g, why := range held.failed {
		prior[g.key] = why
	}
	progress("Taking pre-restore snapshot...", -1, -1)
	undo, err := b.snapshotHeld(ctx, "before restoring "+Shown(m.ID), ByRestore, scope, prior)
	if err != nil {
		return fmt.Errorf("The pre-restore snapshot could not be taken, so nothing was restored: %s", strs.Sentence(err.Error()))
	}
	out.Undo = undo
	u := &putting{undo: b.snapshotDir(undo), after: map[string][]Tally{}}
	if u.undo != "" {
		if u.manifest, _, err = b.read(folder{dir: u.undo}); err != nil {
			log.Warn().Err(err).Str("snapshot", undo).Msg("Pre-restore snapshot is unreadable, skipping live database recopy")
		}
	}
	if err := b.release(scope); err != nil {
		log.Warn().Err(err).Msg("Feature failed to release files before restore, and it reloads them afterwards")
	}
	defer func() {
		b.restored(scope)
		b.markRestored(scope)
	}()
	trusted := out.Signer >= Trusted
	// Clean up temporary files left by any previously interrupted restore in target directories.
	swept := map[string]bool{}
	stagedPattern := stagedName()
	for _, w := range writes {
		if dir := filepath.Dir(w.at); !swept[dir] {
			swept[dir] = true
			sweepLeft(dir, stagedPattern)
		}
	}
	before := b.counts(ctx, writes)
	// Always include fallback link entries in Outcome.Kept, deduplicating links that were staged and then moved into place.
	defer func() {
		for _, stood := range u.stood {
			if !slices.Contains(out.Kept, stood) {
				out.Kept = append(out.Kept, stood)
			}
		}
	}()
	var staged []writing
	settled := 0
	unsettled := rounds(ctx, writes, func(i int, final bool) bool {
		w := writes[i]
		progress("", settled, len(writes))
		why := held.take(w)
		if why == "" {
			// A staged file is written as an untrusted one, so no link in it reaches out of its staging folder.
			why = b.put(ctx, src, w, trusted && w.park == nil, !m.Secrets, u)
			if why == absentTarget && !final {
				return false
			}
		}
		settled++
		held.settled(w)
		switch {
		case why != "":
			out.Failed = append(out.Failed, Shown(w.entry.Name+": "+why))
		case w.park != nil:
			if slices.Contains(u.stood, KeptFile{Member: w.entry.Name, How: KeptJunction}) {
				w.park.Reason = strs.Sentence(w.park.Reason) + " " + stagedJunction
			}
			out.Parked = append(out.Parked, *w.park)
			staged = append(staged, w)
		default:
			// Remove any stale staged copy from an earlier restore now that the file is in place.
			if outer(w.entry.Name) {
				b.unstage(filepath.Join(b.parkedDir(m), filepath.FromSlash(w.entry.Name)))
			}
			out.Written++
		}
		return true
	})
	// A store whose files a cancel left unsettled is let go here, before the features reload.
	held.close()
	if len(unsettled) > 0 {
		return ctx.Err()
	}
	progress("", len(writes), len(writes))
	// A trusted backup stages a file only because no feature used its path when the restore began. The settings the restore just wrote
	// may name that path, so those files are put in place here instead of in a second restore.
	if trusted && len(staged) > 0 {
		out.Parked = b.unpark(ctx, src, m, staged, scope, u, before, progress, out)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	for name, was := range before {
		if now, ok := u.after[name]; ok {
			if fewer := shrunk(name, was, now); fewer != "" {
				out.Fewer = append(out.Fewer, fewer)
			}
		}
	}
	slices.Sort(out.Fewer)
	log.Info().Str("backup", Shown(m.ID)).Int("written", out.Written).Int("failed", len(out.Failed)).Int("parked", len(out.Parked)).
		Strs("profiles", scope.Profiles).Bool("shared", scope.Shared).Msg("Restored backup")
	return nil
}

// unpark moves staged external files from a trusted backup into place when newly restored settings now enable
// their paths. Any existing file at a target path is saved to the pre-restore snapshot first, and existing database
// counts are recorded in before. Returns any files that remain staged along with their reasons.
func (b *Backup) unpark(ctx context.Context, src source, m *Manifest, staged []writing, scope Scope, u *putting, before map[string][]Tally,
	progress Progress, out *Outcome) []Parked {
	b.reread(scope)
	parts, outside := b.rules(scope)
	every := listed(parts)
	var left []Parked
	var writes []writing
	var from []Parked
	groups := map[string]*group{}
	for _, w := range staged {
		own, allowed := b.allowedOutside(outside, w.park.Path)
		if !allowed {
			left = append(left, *w.park)
			continue
		}
		to := writing{entry: w.entry, every: every}
		if !direct(&to, own, w.park.Path) {
			b.unstage(w.park.Staged)
			out.Kept = append(out.Kept, KeptFile{Member: w.entry.Name, How: KeptLocal})
			continue
		}
		to.held = heldAt(groups, own, own.dir, fsx.Resolved(w.park.Path))
		writes, from = append(writes, to), append(from, *w.park)
	}
	if len(writes) == 0 {
		return left
	}
	again := " Restore the backup again to put the file in place, or move it there by hand."
	if dir, need, free, short := lacking(writes); short {
		for _, parked := range from {
			parked.Reason = fmt.Sprintf("Putting the staged files in place requires %s of free space in %s (%s available). Free up space, "+
				"then restore the backup again or move the file there by hand.", strs.Size(float64(need)), dir, strs.Size(float64(free)))
			left = append(left, parked)
		}
		return left
	}
	// Each store a Holder keeps whole is held from before its files are saved into the snapshot until they are all put in place; a store
	// whose hold cannot be had keeps its files staged with the reason.
	held := holdsFor(ctx, writes)
	defer held.close()
	var coverWrites []writing
	for _, w := range writes {
		if held.take(w) == "" {
			coverWrites = append(coverWrites, w)
		}
	}
	// A file is replaced only once the snapshot holds it, so a file that could not be saved keeps its place and the staged one waits.
	unsaved := ""
	if len(coverWrites) > 0 {
		if err := b.cover(ctx, "before restoring "+Shown(m.ID), coverWrites, u, out); err != nil {
			unsaved = "The file at this path could not be saved before replacing it: " + strs.Sentence(err.Error()) + again
			log.Warn().Err(err).Str("backup", Shown(m.ID)).Msg("Failed to save files outside the icebath folder before restore, leaving " +
				"them in place")
		}
	}
	swept := map[string]bool{}
	stagedPattern := stagedName()
	for _, w := range writes {
		if dir := filepath.Dir(w.at); !swept[dir] {
			swept[dir] = true
			sweepLeft(dir, stagedPattern)
		}
	}
	for name, found := range b.counts(ctx, writes) {
		before[name] = found
	}
	progress("Putting files from outside the icebath folder in place...", 0, len(writes))
	settled := 0
	unsettled := rounds(ctx, writes, func(i int, final bool) bool {
		w := writes[i]
		progress("", settled, len(writes))
		if unsaved != "" && fsx.Lexists(w.at) {
			settled++
			held.settled(w)
			from[i].Reason = unsaved
			left = append(left, from[i])
			return true
		}
		why := held.take(w)
		if why == "" {
			why = b.put(ctx, src, w, true, !m.Secrets, u)
			if why == absentTarget && !final {
				return false
			}
		}
		settled++
		held.settled(w)
		if why != "" {
			out.Failed = append(out.Failed, Shown(w.entry.Name+": "+why))
			from[i].Reason = "The file could not be put in place: " + strs.Sentence(why) + again
			left = append(left, from[i])
			return true
		}
		b.unstage(from[i].Staged)
		out.Written++
		return true
	})
	// Leave remaining files staged if the restore was canceled mid-way.
	for _, i := range unsettled {
		left = append(left, from[i])
	}
	if len(unsettled) == 0 {
		progress("", len(writes), len(writes))
	}
	return left
}

// unstage removes the staged copy at path and each folder that leaves empty, up to the folder that holds every restore's staged files.
func (b *Backup) unstage(path string) {
	os.Remove(path)
	top := filepath.Join(b.root(), parkedPart)
	for dir := filepath.Dir(path); fsx.Within(dir, top); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil {
			return
		}
	}
}

// counts returns pre-restore record tallies for existing destination databases.
func (b *Backup) counts(ctx context.Context, writes []writing) map[string][]Tally {
	out := map[string][]Tally{}
	for _, w := range writes {
		if !w.entry.Database || w.park != nil || !fsx.IsFile(w.at) {
			continue
		}
		_, at := b.placedFor(w.entry, w.profile)
		if found, ok := b.tally(ctx, at, w.at); ok {
			out[w.entry.Name] = found
		}
	}
	return out
}

// tally returns domain record counts for the database at path via Tallier or Counter registrants.
func (b *Backup) tally(ctx context.Context, at Kept, path string) ([]Tally, bool) {
	for _, tallier := range capable[Tallier](&b.Registry) {
		if found, ok := tallier.Tally(ctx, at, path); ok && len(found) > 0 {
			return found, true
		}
	}
	for _, counter := range capable[Counter](&b.Registry) {
		if n, what, ok := counter.Count(ctx, at, path); ok {
			return []Tally{{N: n, What: what}}, true
		}
	}
	return nil, false
}

// shrunk formats a warning message if any counted record category decreased between was and now.
func shrunk(name string, was, now []Tally) string {
	var nows, befores []string
	fewer := false
	for _, before := range was {
		at := slices.IndexFunc(now, func(t Tally) bool { return t.What == before.What })
		if at < 0 {
			continue
		}
		fewer = fewer || now[at].N < before.N
		nows = append(nows, strs.Count(int(now[at].N), strs.Singular(now[at].What)))
		befores = append(befores, strs.Thousands(before.N))
	}
	if !fewer {
		return ""
	}
	return fmt.Sprintf("%s has %s now, %s before.", Shown(name), strs.And(nows), strs.And(befores))
}

// put extracts and installs a single backup member, returning an error description or "" on success.
func (b *Backup) put(ctx context.Context, src source, w writing, trusted, bare bool, u *putting) string {
	// A link an earlier member made, or a link or a junction that was there before the restore, may lead a later member outside the
	// part directory or onto a protected Never file. Both folders are resolved through links and junctions alike, so the member is
	// judged at the place the system would write it.
	resolvedDir := fsx.Resolved(filepath.Dir(w.at))
	resolvedPart := fsx.Resolved(w.part)
	if !trusted && !fsx.Within(resolvedDir, resolvedPart) {
		return "destination passes through a link that leads outside the backup directory (only allowed for trusted backups)"
	}
	resolvedAt := filepath.Join(resolvedDir, filepath.Base(w.at))
	if w.keeps(resolvedPart, resolvedAt) {
		return "destination resolves through a link to a protected local file"
	}
	info, err := os.Lstat(resolvedAt)
	linked := err == nil && info.Mode()&os.ModeSymlink != 0
	// A junction always points to a directory (even when broken), so a database cannot be restored into it.
	joined := err == nil && !linked && isJunction(resolvedAt, info)
	// Two member kinds read or update the existing target file directly: databases (restored in place so open
	// handles keep working) and mixed files from secret-free backups (which merge live credentials from the target).
	// All other members are staged and atomically renamed over the destination without following any link there.
	inPlace := w.entry.Database && w.park == nil
	rekeys := bare && w.entry.Mixed && !w.entry.Database && w.park == nil && fsx.IsFile(w.at)
	// live is that file: the destination, or what a link there leads to.
	live := w.at
	if linked && w.entry.Link == "" && (inPlace || rekeys) {
		// Links are followed only when their target stays inside the part (unless the backup is trusted)
		// and does not point to a protected local file. The link itself remains untouched.
		target, err := fsx.Real(resolvedAt)
		if err != nil {
			if inPlace {
				return "database destination is a link to something that is not a file"
			}
			return strs.Sentence(err.Error())
		}
		if !trusted && !fsx.Within(target, resolvedPart) {
			return "destination is a link that leads outside the backup directory (only allowed for trusted backups)"
		}
		if w.keeps(resolvedPart, target) {
			return "destination resolves through a link to a protected local file"
		}
		if info, err := os.Stat(target); inPlace && (err != nil || !info.Mode().IsRegular()) {
			return "database destination is a link to something that is not a file"
		}
		live = target
	}
	switch {
	case inPlace && w.entry.Link == "" && joined:
		return "database destination is a link to something that is not a file"
	case inPlace && w.entry.Link == "" && err == nil && info.IsDir():
		return "destination path is a directory"
	}
	if err := os.MkdirAll(filepath.Dir(w.at), 0o700); err != nil {
		return strs.Sentence(err.Error())
	}
	if w.entry.Link != "" {
		return link(w, trusted, u)
	}
	opened, err := src.member(w.entry)
	if err != nil {
		return strs.Sentence(err.Error())
	}
	defer opened.Close()
	// Cap reads at the manifest size used for free-space checks.
	r, over := bounded(opened, w.entry)
	// Cap the staged filename prefix to 50 chars so PID and random suffix stay under 255-byte filesystem limits.
	staged, err := os.CreateTemp(filepath.Dir(w.at), "."+strs.Head(filepath.Base(w.at), 50)+"."+strconv.Itoa(os.Getpid())+"-*.restore")
	if err != nil {
		return strs.Sentence(err.Error())
	}
	stagedPath := staged.Name()
	// Remove SQLite sidecar files created alongside the staged copy.
	defer sqlitex.Remove(stagedPath)
	// Restrict permissions on the empty staged file before writing bytes. On Windows, new files inherit the parent
	// directory's ACL and os.Chmod does not change DACLs, which would otherwise expose secrets to other accounts.
	if err := fsx.Restrict(staged, mode(w)); err != nil {
		staged.Close()
		return strs.Sentence(err.Error())
	}
	digest := sha256.New()
	_, err = io.Copy(io.MultiWriter(staged, digest), r)
	if err == nil && over() {
		err = &missized{name: w.entry.Name}
	}
	if err == nil {
		err = staged.Sync()
	}
	if closeErr := staged.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return strs.Sentence(err.Error())
	}
	if hexOf(digest) != w.entry.Digest {
		return "checksum mismatch after backup verification"
	}
	// Older backups can include stamped lock files that only record a past lock holder rather than user data.
	if strings.HasSuffix(filepath.Base(w.at), ".lock") && fsx.Stamped(stagedPath) {
		os.Remove(stagedPath)
		return ""
	}
	// Rekey non-database mixed files with live credentials when restoring a secret-free backup. Never rekey staged
	// files, avoiding copying local credentials into the staging directory.
	if rekeys {
		current, err := os.ReadFile(live)
		if err != nil {
			return strs.Sentence(err.Error())
		}
		data, err := os.ReadFile(stagedPath)
		if err != nil {
			return strs.Sentence(err.Error())
		}
		cfg, at := b.placedFor(w.entry, w.profile)
		for _, scrubber := range capable[Scrubber](&b.Registry) {
			data = scrubber.Rekey(cfg, at, data, current)
		}
		if err := os.WriteFile(stagedPath, data, 0o600); err != nil {
			return strs.Sentence(err.Error())
		}
	}
	// A staged database is a plain copy of the checked member, since no live database sits at the staging path to restore over.
	if inPlace {
		// Before writing, recheck the destination so it cannot become a symlink or retarget mid-restore.
		switch info, err := os.Lstat(w.at); {
		case linked && fsx.Resolved(w.at) != live:
			return "database destination is a link that changed while the backup was being restored"
		case !linked && err == nil && info.Mode()&os.ModeSymlink != 0:
			return "database destination became a link while the backup was being restored"
		}
		cfg, at := b.placedFor(w.entry, w.profile)
		// Count records from the staged copy before live processes can modify the restored file.
		written, counted := b.tally(ctx, at, stagedPath)
		if err := b.restoreDatabaseFor(ctx, cfg, at, stagedPath, live, func() error { return b.retake(ctx, u, live) }); err != nil {
			return strs.Sentence(err.Error())
		}
		if counted {
			u.after[w.entry.Name] = written
		}
		if kindOf(w.entry.Kind) == Secret {
			os.Chmod(live, 0o600)
		}
		return ""
	}
	if err := os.Chmod(stagedPath, mode(w)); err != nil {
		return strs.Sentence(err.Error())
	}
	if info, err := os.Lstat(w.at); err == nil && info.IsDir() {
		return "destination path is a directory"
	}
	// The staged copy gets its time before it takes the file's place, so the file never holds the time of the restore: git tells a file
	// rewritten in the second its index was written from an unchanged one by the index's time.
	if !w.entry.Modified.IsZero() {
		os.Chtimes(stagedPath, w.entry.Modified, w.entry.Modified)
	}
	if err := replacePath(stagedPath, w.at, false); err != nil {
		return strs.Sentence(err.Error())
	}
	return ""
}

// restoreDatabase copies staged over live via SQLite online backup, enforcing Floorer checks both
// before and under live's write lock (after before runs) so restored pages always retain raised counters.
func (b *Backup) restoreDatabase(ctx context.Context, e Entry, staged, live string, before func() error) error {
	cfg, at := b.placed(e)
	return b.restoreDatabaseFor(ctx, cfg, at, staged, live, before)
}

// restoreDatabaseFor copies staged over live using the resolved target profile Config and Kept metadata.
func (b *Backup) restoreDatabaseFor(ctx context.Context, cfg *config.Config, at Kept, staged, live string, before func() error) error {
	floorers := capable[Floorer](&b.Registry)
	floor := func() error {
		for _, floorer := range floorers {
			if _, err := floorer.Floor(ctx, cfg, at, staged, live); err != nil {
				return err
			}
		}
		return nil
	}
	if err := floor(); err != nil {
		return err
	}
	return sqlitex.RestoreWith(ctx, staged, live, restoreWait, func() error {
		if before != nil {
			if err := before(); err != nil {
				return err
			}
		}
		return floor()
	})
}

// restoreCopy stages a byte copy of from beside live and restores it via restoreDatabase,
// avoiding any SQLite writes or sidecars in the source snapshot directory.
func (b *Backup) restoreCopy(ctx context.Context, e Entry, from, live string, before func() error) error {
	if err := os.MkdirAll(filepath.Dir(live), 0o700); err != nil {
		return err
	}
	staged, err := os.CreateTemp(filepath.Dir(live), "."+strs.Head(filepath.Base(live), 50)+"."+strconv.Itoa(os.Getpid())+"-*.restore")
	if err != nil {
		return err
	}
	stagedPath := staged.Name()
	defer sqlitex.Remove(stagedPath)
	// Restricting the staged copy to the current user before writing prevents inheriting permissive parent ACLs on Windows.
	if err := fsx.Restrict(staged, 0o600); err != nil {
		staged.Close()
		return err
	}
	in, err := os.Open(from)
	if err == nil {
		_, err = io.Copy(staged, in)
		in.Close()
	}
	if err == nil {
		err = staged.Sync()
	}
	if closeErr := staged.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return b.restoreDatabase(ctx, e, stagedPath, live, before)
}

// retake refreshes live's copy inside the pre-restore undo snapshot while holding live's write lock,
// capturing any commits made right before restore overwrites the database.
func (b *Backup) retake(ctx context.Context, u *putting, live string) error {
	if u == nil || u.manifest == nil {
		return nil
	}
	target := fsx.Resolved(live)
	at := slices.IndexFunc(u.manifest.Members, func(e Entry) bool {
		place, ok := b.livePath(e.Name)
		return ok && e.Database && e.Link == "" && fsx.Resolved(place) == target
	})
	if at < 0 {
		return nil
	}
	dst := folder{dir: u.undo}.path(u.manifest.Members[at].Name)
	dir, base, pid := filepath.Dir(dst), filepath.Base(dst), strconv.Itoa(os.Getpid())
	fresh, aside := filepath.Join(dir, "."+base+"."+pid+".fresh"), filepath.Join(dir, "."+base+"."+pid+".aside")
	sqlitex.Remove(fresh)
	defer sqlitex.Remove(fresh)
	if !fsx.IsFile(live) {
		return nil
	}
	if err := sqlitex.Copy(ctx, live, fresh, copyWait); err != nil {
		// If live is corrupt, leave the earlier snapshot copy intact so restore can replace it.
		if ctx.Err() == nil && sqlitex.Check(ctx, live, true, true, checkLimit).Valid == sqlitex.Bad {
			log.Warn().Err(err).Str("database", live).Msg("Failed to recopy damaged database into pre-restore snapshot, keeping the " +
				"initial snapshot copy")
			return nil
		}
		return fmt.Errorf("Failed to recopy %s into snapshot %s: %s", live, filepath.Base(u.undo), strs.Sentence(err.Error()))
	}
	digest, size, err := digestOf(fresh)
	if err != nil {
		return err
	}
	next := *u.manifest
	next.Members = slices.Clone(u.manifest.Members)
	next.Members[at].Digest, next.Members[at].Size = digest, size
	if info, err := os.Lstat(live); err == nil {
		next.Members[at].Modified = info.ModTime().UTC()
	}
	manifest, signature, err := b.seal(&next)
	if err != nil {
		return err
	}
	manifestPath, signaturePath := filepath.Join(u.undo, manifestName), filepath.Join(u.undo, signatureName)
	oldManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	oldSignature, err := os.ReadFile(signaturePath)
	if err != nil {
		return err
	}
	// Remove stale SQLite sidecars left by prior reads of the replaced snapshot copy.
	for _, journal := range sqlitex.Journals(dst) {
		os.Remove(journal)
	}
	if err := fsx.Retry(func() error { return os.Rename(dst, aside) }); err != nil {
		return err
	}
	back := func() {
		if err := fsx.Retry(func() error { return os.Rename(aside, dst) }); err != nil {
			log.Error().Err(err).Str("snapshot", u.undo).Str("copy", aside).Msg("Failed to restore previous snapshot copy after recopy " +
				"error, leaving the backup copy beside the target")
		}
	}
	if err := fsx.Retry(func() error { return os.Rename(fresh, dst) }); err != nil {
		back()
		return err
	}
	if err := fsx.Write(manifestPath, manifest, 0o600); err != nil {
		os.Remove(dst)
		back()
		return err
	}
	if err := fsx.Write(signaturePath, signature, 0o600); err != nil {
		os.Remove(dst)
		back()
		if err := fsx.Write(manifestPath, oldManifest, 0o600); err != nil {
			log.Error().Err(err).Str("snapshot", u.undo).Msg("Failed to restore manifest in pre-restore snapshot")
		}
		if err := fsx.Write(signaturePath, oldSignature, 0o600); err != nil {
			log.Error().Err(err).Str("snapshot", u.undo).Msg("Failed to restore signature in pre-restore snapshot")
		}
		return err
	}
	os.Remove(aside)
	u.manifest = &next
	return nil
}

// digestOf returns the hex-encoded SHA-256 checksum and byte size of path.
func digestOf(path string) (string, int64, error) {
	in, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	digest := sha256.New()
	n, err := io.Copy(digest, in)
	if err != nil {
		return "", 0, err
	}
	return hexOf(digest), n, nil
}

// mode computes the file permissions for a restored file (always 0600 for Secret entries).
func mode(w writing) fs.FileMode {
	if kindOf(w.entry.Kind) == Secret {
		return 0o600
	}
	if info, err := os.Lstat(w.at); err == nil && info.Mode().IsRegular() {
		return info.Mode().Perm()
	}
	m := fs.FileMode(w.entry.Mode) & 0o755
	if m&0o100 == 0 {
		m &^= 0o111
	}
	return m | 0o600
}

// link recreates a symlink member, confining untrusted backups to targets inside the part directory.
// Targets are resolved from the real destination directory using fsx.Leads so symlink chains, parent traversals,
// and pre-existing junctions cannot escape the part. When symlinks cannot be created, fallback creation writes
// a junction or file copy and records the status line.
func link(w writing, trusted bool, u *putting) string {
	text := w.entry.Link
	if !trusted {
		resolvedDir := fsx.Resolved(filepath.Dir(w.at))
		resolvedPart := fsx.Resolved(w.part)
		resolvedTarget, followed := fsx.Leads(resolvedDir, text)
		// Rooted targets always escape the part (Windows resolves leading separators against the volume root),
		// and symlink loops cannot resolve inside the part either.
		inside := followed && !fsx.Rooted(text) && fsx.Within(resolvedTarget, resolvedPart)
		if !inside {
			return "symlink target escapes backup directory (only allowed for trusted backups)"
		}
		if relTarget, err := filepath.Rel(resolvedPart, resolvedTarget); err == nil && relTarget != "." && filepath.IsLocal(relTarget) {
			// Check against the current target file on disk (missing targets have size 0).
			var there int64
			if info, err := os.Lstat(resolvedTarget); err == nil {
				there = info.Size()
			}
			if keepsOwn(w.own, filepath.ToSlash(relTarget), there, resolvedTarget) {
				return "symlink target points to a protected local file"
			}
		}
	}
	existing, lerr := os.Lstat(w.at)
	if lerr == nil && existing.IsDir() && existing.Mode()&fs.ModeSymlink == 0 {
		return "destination path is a directory"
	}
	// Never remove an existing destination before symlink creation or fallback staging succeeds, so failed retries
	// (such as absentTarget or LinkRefused) leave the previous entry intact.
	var err error
	if errors.Is(lerr, fs.ErrNotExist) {
		err = os.Symlink(text, w.at)
	} else {
		var staged string
		staged, err = stageLink(w.at, text)
		if err == nil {
			if err = replacePath(staged, w.at, folderLinksBlock); err != nil {
				os.Remove(staged)
				return strs.Sentence(err.Error())
			}
			return ""
		}
	}
	switch {
	case err == nil:
		return ""
	case !fsx.LinkRefused(err):
		return strs.Sentence(err.Error())
	}
	how, why := stand(w, err)
	if why == "" {
		u.stood = append(u.stood, KeptFile{Member: w.entry.Name, How: how})
	}
	return why
}

// isJunction reports whether info at path is a Windows junction (live or broken).
func isJunction(path string, info fs.FileInfo) bool {
	if info.Mode()&fs.ModeIrregular == 0 {
		return false
	}
	_, _, ok := fsx.Joint(path)
	return ok || fsx.IsDir(path)
}

// isBlockingLink reports whether path is a Windows junction or directory/dangling symlink that prevents direct rename.
func isBlockingLink(path string, info fs.FileInfo) bool {
	if isJunction(path, info) {
		return true
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fsx.IsDir(path) || !fsx.Exists(path)
	}
	return false
}

// uniqueBeside returns a unique sibling staging path matching stagedName so crashes are swept on the next restore.
func uniqueBeside(dst string) (string, error) {
	dir := filepath.Dir(dst)
	prefix := "." + strs.Head(filepath.Base(dst), 50) + "." + strconv.Itoa(os.Getpid()) + "-"
	for range 32 {
		var raw [8]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return "", err
		}
		candidate := filepath.Join(dir, prefix+strconv.FormatUint(binary.LittleEndian.Uint64(raw[:]), 10)+".restore")
		if !fsx.Lexists(candidate) {
			return candidate, nil
		}
	}
	return "", fs.ErrExist
}

// stageLink creates a temporary symlink beside dst without disturbing dst.
func stageLink(dst, text string) (string, error) {
	dir := filepath.Dir(dst)
	prefix := "." + strs.Head(filepath.Base(dst), 50) + "." + strconv.Itoa(os.Getpid()) + "-"
	for range 32 {
		var raw [8]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return "", err
		}
		candidate := filepath.Join(dir, prefix+strconv.FormatUint(binary.LittleEndian.Uint64(raw[:]), 10)+".restore")
		err := os.Symlink(text, candidate)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return candidate, err
	}
	return "", fs.ErrExist
}

// stageJunction creates a temporary junction beside dst without disturbing dst.
func stageJunction(dst, target, text string) (string, error) {
	dir := filepath.Dir(dst)
	prefix := "." + strs.Head(filepath.Base(dst), 50) + "." + strconv.Itoa(os.Getpid()) + "-"
	for range 32 {
		var raw [8]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return "", err
		}
		candidate := filepath.Join(dir, prefix+strconv.FormatUint(binary.LittleEndian.Uint64(raw[:]), 10)+".restore")
		err := fsx.LinkJunction(target, text, candidate)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return candidate, err
	}
	return "", fs.ErrExist
}

// replacePath moves staged onto dst, leaving dst intact if the swap fails.
// When Windows cannot rename directly over dst (such as placing a junction or replacing a junction or directory symlink),
// dst is renamed aside first and restored if landing staged fails.
func replacePath(staged, dst string, stagedIsDir bool) error {
	existing, err := os.Lstat(dst)
	needSwap := err == nil && (stagedIsDir || (folderLinksBlock && isBlockingLink(dst, existing)))
	if !needSwap {
		return fsx.Retry(func() error { return os.Rename(staged, dst) })
	}
	aside, err := uniqueBeside(dst)
	if err != nil {
		return err
	}
	if err := fsx.Retry(func() error { return os.Rename(dst, aside) }); err != nil {
		return err
	}
	if err := fsx.Retry(func() error { return os.Rename(staged, dst) }); err != nil {
		_ = fsx.Retry(func() error { return os.Rename(aside, dst) })
		return err
	}
	os.Remove(aside)
	return nil
}

// stagedJunction is appended to a staged link's reason when replaced by a Windows junction.
// Because a junction stores an absolute target path pointing into the staging directory, moving it directly
// to its destination would leave it pointing back at the staging directory.
const stagedJunction = "This entry is a junction to a folder staged beside it. Do not move it directly. Instead, create a link " +
	"at its destination pointing to the moved folder."

// absentTarget is returned when symlink creation fails and the target does not exist yet.
// Links pointing to other backup links receive this error until their target is restored, triggering a retry pass.
const absentTarget = "symlink cannot be created here and its target does not exist, so no fallback copy could be made"

// stand creates a fallback directory junction or file copy when symlink creation fails with refused.
// Only targets inside the restored part are eligible, and protected local files are never copied (to prevent
// later backups from including them). It returns KeptCopy or KeptJunction, or a failure reason.
func stand(w writing, refused error) (how, why string) {
	// Unwrapping os.LinkError avoids repeating the link paths.
	if linking, ok := errors.AsType[*os.LinkError](refused); ok {
		refused = linking.Err
	}
	cannot := "symlink cannot be created here (" + strings.TrimSuffix(refused.Error(), ".") + "), and "
	dir, part := fsx.Resolved(filepath.Dir(w.at)), fsx.Resolved(w.part)
	named := filepath.FromSlash(w.entry.Link)
	if !filepath.IsAbs(named) {
		if fsx.Rooted(named) {
			// A volume-relative root path resolves against the drive root, outside the part.
			return "", cannot + "its target is outside the restored folder, so it cannot be replaced with a fallback copy"
		}
		named = filepath.Join(dir, named)
	}
	// Resolving the link target across intermediate links and junctions before checking bounds and copying.
	target, followed := fsx.Leads(dir, w.entry.Link)
	if !followed || !fsx.Within(target, part) {
		return "", cannot + "its target is outside the restored folder, so it cannot be replaced with a fallback copy"
	}
	info, err := os.Stat(target)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", absentTarget
	case err != nil:
		return "", cannot + "its target could not be read: " + strs.Sentence(err.Error())
	case info.IsDir():
		// Creating the junction beside the destination first avoids destroying an existing entry at w.at on failure.
		staged, err := stageJunction(w.at, named, w.entry.Link)
		if err != nil {
			return "", cannot + "no junction to the target folder could be created: " + strs.Sentence(err.Error())
		}
		if err := replacePath(staged, w.at, true); err != nil {
			os.Remove(staged)
			return "", cannot + "no junction to the target folder could be created: " + strs.Sentence(err.Error())
		}
		return KeptJunction, ""
	case !info.Mode().IsRegular():
		return "", cannot + "its target is neither a file nor a folder, so no fallback copy can be made"
	}
	if rel, err := filepath.Rel(part, target); err == nil && keepsOwn(w.own, rel, info.Size(), target) {
		return "", cannot + "its target is a protected local file, which is never copied"
	}
	if free, _, ok := fsx.Disk(dir); ok && info.Size() > free {
		return "", cannot + "there is not enough free space to copy its target instead"
	}
	// Creating the copy beside the destination lets us apply ACL restrictions before writing any bytes
	// so secrets never inherit a permissive parent DACL on Windows.
	in, err := os.Open(target)
	if err != nil {
		return "", cannot + "its target could not be copied instead: " + strs.Sentence(err.Error())
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return "", cannot + "its target could not be copied instead: " + strs.Sentence(err.Error())
	}
	perm := st.Mode().Perm()
	if kindOf(w.entry.Kind) == Secret {
		perm = 0o600
	}
	staged, err := os.CreateTemp(filepath.Dir(w.at), "."+strs.Head(filepath.Base(w.at), 50)+"."+strconv.Itoa(os.Getpid())+"-*.restore")
	if err != nil {
		return "", cannot + "its target could not be copied instead: " + strs.Sentence(err.Error())
	}
	stagedPath := staged.Name()
	if err := fsx.Restrict(staged, perm); err != nil {
		staged.Close()
		os.Remove(stagedPath)
		return "", cannot + "its target could not be copied instead: " + strs.Sentence(err.Error())
	}
	_, err = io.Copy(staged, in)
	if err == nil {
		err = staged.Sync()
	}
	if closeErr := staged.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(stagedPath, perm)
	}
	if err == nil {
		_ = os.Chtimes(stagedPath, time.Now(), st.ModTime())
		err = replacePath(stagedPath, w.at, false)
	}
	if err != nil {
		os.Remove(stagedPath)
		return "", cannot + "its target could not be copied instead: " + strs.Sentence(err.Error())
	}
	return KeptCopy, ""
}

// rounds invokes place for each entry in writes, running regular files before symlinks so fallback copies
// and junctions find their targets already restored. If place returns false (missing target), that entry is retried
// in subsequent passes, with final set to true once a full pass makes no progress. Stops early when ctx is canceled
// and returns any unsettled entry indexes.
func rounds(ctx context.Context, writes []writing, place func(i int, final bool) bool) []int {
	order := make([]int, 0, len(writes))
	for _, links := range []bool{false, true} {
		for i, w := range writes {
			if (w.entry.Link != "") == links {
				order = append(order, i)
			}
		}
	}
	for final := false; len(order) > 0; {
		var waiting []int
		for at, i := range order {
			if ctx.Err() != nil {
				return append(waiting, order[at:]...)
			}
			if !place(i, final) {
				waiting = append(waiting, i)
			}
		}
		final = len(waiting) == len(order)
		order = waiting
	}
	return nil
}

// Relinked summarizes Outcome.Kept. It returns the count of local files the restore left as they were and the sentence that says which
// links it replaced with copies or junctions, and why, or "" when it replaced none.
func Relinked(kept []KeptFile) (int, string) {
	local, copies, junctions := 0, 0, 0
	for _, one := range kept {
		switch one.How {
		case KeptCopy:
			copies++
		case KeptJunction:
			junctions++
		default:
			local++
		}
	}
	var made []string
	switch {
	case copies == 1:
		made = append(made, "1 link with a file copy")
	case copies > 1:
		made = append(made, strs.Count(copies, "link")+" with file copies")
	}
	switch {
	case junctions == 1:
		made = append(made, "1 link with a folder junction")
	case junctions > 1:
		made = append(made, strs.Count(junctions, "link")+" with folder junctions")
	}
	if len(made) == 0 {
		return local, ""
	}
	said := "Symbolic links cannot be created here, so the restore replaced " + strs.And(made) + "."
	if copies > 0 {
		said += " Copies do not follow later changes to the original file."
	}
	return local, said + " On Windows, enable Developer Mode and restore the backup again to create symbolic links."
}
