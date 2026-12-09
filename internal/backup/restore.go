package backup

import (
	"context"
	"crypto/sha256"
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a restore is asked to write back
type Restoring struct {
	// Profiles of the backup whose folders it writes back, every one it holds when none
	Profiles []string
	// What every profile shares, and what lay outside icebath's folder, is left as it is
	Alone bool
	// Only what every profile shares, and what lay outside icebath's folder, is written back, no profile's folder
	Common bool
	// The one profile asked for is written back under this name, as a new profile or over the one of that name
	As string
	// The user confirmed restoring a backup another installation signed, or none signed
	Trust bool
	// The windows working on the profiles may go on while their files are written over
	Others bool
	// Window that asks, which never counts among the windows on the profiles
	Window string
}

// What a restore did
type Outcome struct {
	Manifest *Manifest
	Signer   Signer
	// What it wrote over
	Scope Scope
	// Files written back
	Written int
	// Files of the backup this computer keeps its own of, such as a lock or what no backup holds, and those that could not be written, each
	// with why
	Kept   []string
	Failed []string
	// Snapshot of what it wrote over, taken first, which restores it as it was
	Undo string
	// Stores that hold fewer records than before, each a sentence
	Fewer []string
	// Terminals working on the profiles, which stopped it with nothing done until the one asking says to go ahead
	Windows int
}

// Refusal of a backup signed by another installation or by none, until the user says to restore it all the same
type UntrustedError struct {
	Signer Signer
	Key    string
}

func (e *UntrustedError) Error() string {
	if e.Signer == Unsigned {
		return "This backup is not signed, so its origin and integrity can't be verified. Restore it only if you know where it " +
			"came from, and confirm to continue."
	}
	return "Another installation signed this backup with the key " + e.Key + ". Restore it only if you made it there, and confirm to " +
		"continue. Add the key to Trusted keys in /settings to restore its backups without asking."
}

// Registrant whose databases hand out numbers that must never be handed out twice, such as the epochs of the processes that write a store
// and the sequence of what it admitted, so a restore of an older copy keeps them from going back
type Floorer interface {
	// Raises the numbers the database at staged hands out next to those the database at live handed out, where those of live are higher.
	// staged is a private copy a restore writes over live, which is what at names, and live may not be there yet. It reports whether it
	// raised any. A live database whose numbers can't be read refuses the restore with the error, because a restore over it could hand a
	// number out again. Nothing for what the feature does not keep
	Floor(ctx context.Context, cfg *config.Config, at Kept, staged, live string) (bool, error)
}

// Registrant whose databases hold records of more than one sort a user counts, such as the sessions of a store and their messages, so a
// restore that leaves fewer of any sort says so
type Tallier interface {
	// How many records of each sort the database at the path holds, which is what at names, in the order a user reads them. False for what
	// the feature does not keep, or a database that can't be counted
	Tally(ctx context.Context, at Kept, path string) ([]Tally, bool)
}

// How many records of one sort a database holds, and what they are in the plural
type Tally struct {
	N    int64
	What string
}

// How long the restore of a database waits for the connections that hold it
const restoreWait = 30 * time.Second

// One member a restore writes, and where
type writing struct {
	entry Entry
	at    string
	// Folder of the part it is written into, which a link of an archive not trusted must stay in
	part string
	// Profile the part is of on this computer, empty for the others
	profile string
}

// Writes the backup at the path, an archive or the folder of a snapshot, back into this installation: its every member checked against
// its digest before anything changes, a snapshot taken of what it writes over, the profiles held from every rename and delete while
// nothing runs in them, and every icebath of this computer told to take the files up again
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

// restore restores while the backup and restore lock is held.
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
		return out, errors.New("This backup's signature is invalid. Its manifest changed after signing, so nothing was restored.")
	case signer < Trusted && !r.Trust:
		return out, &UntrustedError{Signer: signer, Key: m.Key}
	}
	writes, kept, scope, err := b.writings(m, r)
	if err != nil {
		return out, err
	}
	out.Scope, out.Kept = scope, kept
	if len(writes) == 0 {
		return out, errors.New("The backup contains none of the requested parts, so nothing was restored.")
	}
	// Every member is read whole and found as it was taken before anything is written
	progress("Checking the backup...", 0, len(writes))
	scratch, err := os.MkdirTemp("", "icebath-restore-check-")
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
		if problem := b.check(ctx, src, w.entry, scratch); problem != "" {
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
		names, err := b.profiles.Names()
		if err != nil {
			return out, err
		}
		held = strs.Unique(append(held, names...))
	}
	windows, err := b.profiles.Hold(held, r.Window, r.Others, func() error {
		return b.putBack(ctx, src, m, writes, scope, progress, &out)
	})
	out.Windows = windows
	return out, err
}

// What of the backup a restore writes and where, the files of it this computer keeps its own of with why, and what it writes over
func (b *Backup) writings(m *Manifest, r Restoring) ([]writing, []string, Scope, error) {
	held := heldProfiles(m)
	asked := r.Profiles
	switch {
	case r.Common && (r.Alone || !m.Holds(sharedPart)):
		return nil, nil, Scope{}, errors.New("The backup has no shared data.")
	case r.Common:
		asked = nil
	case len(asked) == 0:
		asked = held
	}
	for _, name := range asked {
		if !slices.Contains(held, name) {
			return nil, nil, Scope{}, fmt.Errorf("The backup has no profile named %s. It has %s.", name, strs.Or(held))
		}
	}
	as := strings.TrimSpace(r.As)
	if as != "" {
		if len(asked) != 1 {
			return nil, nil, Scope{}, errors.New("Pick one profile from the backup to restore under another name.")
		}
		if !config.Named(as) {
			return nil, nil, Scope{}, fmt.Errorf("%q can't be the name of a profile. Use lower case letters, digits, dashes and underscores.", as)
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
	// This computer's features decide what of the backup they keep their own of
	parts := map[string]*part{}
	found, err := b.parts(b.present(scope.Profiles), true)
	if err != nil {
		return nil, nil, Scope{}, err
	}
	for _, p := range found {
		parts[p.name] = p
	}
	var out []writing
	var kept []string
	for _, e := range m.Members {
		w := writing{entry: e}
		var rel string
		var own *part
		switch {
		case kindOf(e.Kind) == Never:
			continue
		case strings.HasPrefix(e.Name, sharedPart+"/"):
			if !scope.Shared {
				continue
			}
			rel, w.part, own = strings.TrimPrefix(e.Name, sharedPart+"/"), b.root(), parts[sharedPart]
		case strings.HasPrefix(e.Name, profilesPart+"/"):
			name, rest, _ := strings.Cut(strings.TrimPrefix(e.Name, profilesPart+"/"), "/")
			if !slices.Contains(asked, name) {
				continue
			}
			w.profile = target(name)
			rel, w.part, own = rest, b.config.ProfileDir(w.profile), parts[profilesPart+"/"+w.profile]
		default:
			at, ok := outsidePath(e.Name)
			if !ok || r.Alone {
				continue
			}
			w.at, w.part = at, filepath.Dir(at)
			out = append(out, w)
			continue
		}
		local := filepath.FromSlash(rel)
		if rel == "" || !filepath.IsLocal(local) {
			return nil, nil, Scope{}, fmt.Errorf("The backup names %s, which lies outside its part, so nothing was restored.", e.Name)
		}
		if keepsOwn(own, rel) {
			kept = append(kept, e.Name+": this computer keeps its own")
			continue
		}
		w.at = filepath.Join(w.part, local)
		out = append(out, w)
	}
	return out, kept, scope, nil
}

// Whether this computer keeps its own of the file at the path below the part, so a restore never writes over it: what its features say no
// backup holds, and the files of the moment such as locks. The part is nil for a profile this computer does not have yet
func keepsOwn(p *part, rel string) bool {
	names := strings.Split(rel, "/")
	if passing(names[len(names)-1], 0) {
		return true
	}
	if p == nil {
		return false
	}
	decided, ok := p.decide(names)
	return ok && decided.kind == Never
}

// Why the volumes the restore writes to can't take what it writes, empty when they can or can't be measured: each needs what the files add
// beyond those they replace, and room to stage the largest
func room(writes []writing) string {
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
			return fmt.Sprintf("Restoring this backup needs %s free under %s, and %s is, so nothing was restored. Free some space and try again.",
				strs.Size(float64(v.need+v.largest)), dir, strs.Size(float64(free)))
		}
	}
	return ""
}

// Nearest folder at or above the path that is there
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

// What the writes of one restore share: the snapshot of what it writes over, whose copy of each database is taken again right before the
// restore first changes that database, and the records each database it wrote holds
type putting struct {
	// Folder and manifest of the snapshot of what the restore writes over, the manifest nil when there is none or it does not read
	undo     string
	manifest *Manifest
	// Records of each sort each database written holds, by its member, counted in the copy written
	after map[string][]Tally
}

// Writes the members back while the profiles are held: a snapshot of what it writes over first, the features that hold their files let
// go of them, every member written, then every icebath of this computer told to take them up again
func (b *Backup) putBack(ctx context.Context, src source, m *Manifest, writes []writing, scope Scope, progress Progress, out *Outcome) error {
	progress("Taking a snapshot of what the restore writes over...", -1, -1)
	undo, err := b.snapshot(ctx, "before restoring "+m.ID, ByRestore, scope)
	if err != nil {
		return fmt.Errorf("A snapshot of what the restore writes over could not be taken, so nothing was restored: %s", strs.Sentence(err.Error()))
	}
	out.Undo = undo
	u := &putting{undo: b.snapshotDir(undo), after: map[string][]Tally{}}
	if u.undo != "" {
		if u.manifest, _, err = b.read(folder{dir: u.undo}); err != nil {
			log.Warn().Err(err).Str("snapshot", undo).Msg("The snapshot taken before a restore does not read, so its copies of the databases " +
				"are not taken again right before the restore changes them")
		}
	}
	if err := b.release(scope); err != nil {
		log.Warn().Err(err).Msg("A feature could not release its files before a restore. It reloads them afterwards")
	}
	defer func() {
		b.restored(scope)
		b.markRestored(scope)
	}()
	trusted := out.Signer >= Trusted
	// What a restore cut short before staged beside the places this one writes goes first
	swept := map[string]bool{}
	for _, w := range writes {
		if dir := filepath.Dir(w.at); !swept[dir] {
			swept[dir] = true
			sweepLeft(dir, stagedName)
		}
	}
	before := b.counts(ctx, writes)
	for i, w := range writes {
		if err := ctx.Err(); err != nil {
			return err
		}
		progress("", i, len(writes))
		if why := b.put(ctx, src, w, trusted, !m.Secrets, u); why != "" {
			out.Failed = append(out.Failed, w.entry.Name+": "+why)
			continue
		}
		out.Written++
	}
	progress("", len(writes), len(writes))
	for name, was := range before {
		if now, ok := u.after[name]; ok {
			if fewer := shrunk(name, was, now); fewer != "" {
				out.Fewer = append(out.Fewer, fewer)
			}
		}
	}
	slices.Sort(out.Fewer)
	log.Info().Str("backup", m.ID).Int("written", out.Written).Int("failed", len(out.Failed)).Strs("profiles", scope.Profiles).
		Bool("shared", scope.Shared).Msg("Restored a backup")
	return nil
}

// Records of each sort each database the restore writes holds now, by its member, as the features that count them count
func (b *Backup) counts(ctx context.Context, writes []writing) map[string][]Tally {
	out := map[string][]Tally{}
	for _, w := range writes {
		if !w.entry.Database || !fsx.IsFile(w.at) {
			continue
		}
		_, at := b.placed(w.entry)
		if found, ok := b.tally(ctx, at, w.at); ok {
			out[w.entry.Name] = found
		}
	}
	return out
}

// How many records of each sort the database at the path holds, which is what at names, as the feature that keeps it counts them: by
// every sort for a feature that counts more than one, by one sort for one that counts one. False when no feature counts it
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

// The sentence that says the database of the member holds fewer records of some sort now than before, every sort it counts named with
// both counts, such as "shared/sessions.db has 3 sessions and 40 messages now, 4 and 52 before." Empty when no sort holds fewer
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
	return fmt.Sprintf("%s has %s now, %s before.", name, strs.And(nows), strs.And(befores))
}

// put writes one member over its location and returns why it failed, empty when it succeeded: a database into the file in use through
// SQLite, with the numbers it hands out kept from going back and the copy of it the snapshot of what the restore writes over holds taken
// again right before it changes, a link when it stays in its part or the backup is trusted, a file from a backup without keys with the
// current file's credentials restored, and any other file through a temporary file beside it that replaces it.
func (b *Backup) put(ctx context.Context, src source, w writing, trusted, bare bool, u *putting) string {
	if err := os.MkdirAll(filepath.Dir(w.at), 0o700); err != nil {
		return strs.Sentence(err.Error())
	}
	if w.entry.Link != "" {
		return link(w, trusted)
	}
	r, err := src.open(w.entry.Name)
	if err != nil {
		return strs.Sentence(err.Error())
	}
	defer r.Close()
	// The staged file's name keeps at most 50 characters of the restored file's name, so with the process id and the random part beside
	// it the name stays within the file system's 255-byte limit even when each character takes 4 bytes.
	staged, err := os.CreateTemp(filepath.Dir(w.at), "."+strs.Head(filepath.Base(w.at), 50)+"."+strconv.Itoa(os.Getpid())+"-*.restore")
	if err != nil {
		return strs.Sentence(err.Error())
	}
	stagedPath := staged.Name()
	// The journals SQLite keeps beside a staged database once it reads or raises it go with it
	defer sqlitex.Remove(stagedPath)
	digest := sha256.New()
	_, err = io.Copy(io.MultiWriter(staged, digest), r)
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
		return "its bytes changed since the backup was checked"
	}
	// Only a file that holds credentials among other things is read here, never a database, which only SQLite reads
	if bare && w.entry.Mixed && !w.entry.Database && fsx.IsFile(w.at) {
		live, err := os.ReadFile(w.at)
		if err != nil {
			return strs.Sentence(err.Error())
		}
		data, err := os.ReadFile(stagedPath)
		if err != nil {
			return strs.Sentence(err.Error())
		}
		cfg, at := b.placed(w.entry)
		if w.profile != "" {
			cfg = b.config.In(w.profile)
		}
		for _, scrubber := range capable[Scrubber](&b.Registry) {
			data = scrubber.Rekey(cfg, at, data, live)
		}
		if err := os.WriteFile(stagedPath, data, 0o600); err != nil {
			return strs.Sentence(err.Error())
		}
	}
	if w.entry.Database {
		_, at := b.placed(w.entry)
		// The copy written is counted, not the file in use, which another icebath may write again once the restore is through
		written, counted := b.tally(ctx, at, stagedPath)
		if err := b.restoreDatabase(ctx, w.entry, stagedPath, w.at, func() error { return b.retake(ctx, u, w.at) }); err != nil {
			return strs.Sentence(err.Error())
		}
		if counted {
			u.after[w.entry.Name] = written
		}
		if kindOf(w.entry.Kind) == Secret {
			os.Chmod(w.at, 0o600)
		}
		return ""
	}
	if err := os.Chmod(stagedPath, mode(w)); err != nil {
		return strs.Sentence(err.Error())
	}
	if info, err := os.Lstat(w.at); err == nil && info.IsDir() {
		return "a folder is where the file goes"
	}
	if err := fsx.Retry(func() error { return os.Rename(stagedPath, w.at) }); err != nil {
		return strs.Sentence(err.Error())
	}
	if !w.entry.Modified.IsZero() {
		os.Chtimes(w.at, w.entry.Modified, w.entry.Modified)
	}
	return ""
}

// restoreDatabase writes the database at staged, a private copy of what a backup holds of the member, over the database at live through
// SQLite, page by page into the file in place so the processes that hold it read the restored pages. Every feature that keeps the numbers
// of the database from going back raises those of staged first to the ones live handed out. Right before live first changes, while the
// restore holds its write lock so no other connection can commit to it, before runs, and the numbers are raised again to any live handed
// out since: such a change of staged makes SQLite start its copy over from the first page, so the pages that land hold the raised numbers.
// A before that fails, like a floor that can't be read, stops the restore with live unchanged. staged is changed, so it is never a copy a
// user keeps
func (b *Backup) restoreDatabase(ctx context.Context, e Entry, staged, live string, before func() error) error {
	cfg, at := b.placed(e)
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

// restoreCopy restores the database at from over the database at live as restoreDatabase does, through a private copy of the bytes of from
// staged beside live under the name a restore stages with, which goes whatever happens. from itself is only read as bytes, never opened
// through SQLite, so a snapshot it lies in stays as its manifest names it, with no journal left beside it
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

// retake copies the database at live into the snapshot of what the restore writes over, in place of the copy the snapshot took a moment
// before, so the snapshot holds every commit the database acknowledged until the restore changed it. It runs while the restore holds the
// write lock of live, which a reader of SQLite reads past. A database the snapshot holds no copy of, such as one over its size limit, stays
// out of it, and so does one no longer there or one SQLite finds damaged, which keeps the copy the snapshot took. The copy is taken whole
// through SQLite beside the earlier one, its digest and size go into the manifest, and the manifest is sealed again. The earlier copy goes
// aside first, so a step that fails puts it, the manifest and the signature back and leaves the snapshot as it was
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
		// A file whose bytes SQLite finds wrong holds no commit to keep, and the restore exists to replace it
		if ctx.Err() == nil && sqlitex.Check(ctx, live, true, true, checkLimit).Valid == sqlitex.Bad {
			log.Warn().Err(err).Str("database", live).Msg("A damaged database could not be copied again into the snapshot taken before a " +
				"restore, which keeps the copy it took")
			return nil
		}
		return fmt.Errorf("The copy of %s in the snapshot %s could not be taken again: %s", live, filepath.Base(u.undo), strs.Sentence(err.Error()))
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
	// The journals a read of the earlier copy left beside it belong to that copy and to none that takes its name
	for _, journal := range sqlitex.Journals(dst) {
		os.Remove(journal)
	}
	if err := fsx.Retry(func() error { return os.Rename(dst, aside) }); err != nil {
		return err
	}
	back := func() {
		if err := fsx.Retry(func() error { return os.Rename(aside, dst) }); err != nil {
			log.Error().Err(err).Str("snapshot", u.undo).Str("copy", aside).Msg("A copy in the snapshot taken before a restore could not be " +
				"put back after taking it again failed. It is kept beside its place")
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
			log.Error().Err(err).Str("snapshot", u.undo).Msg("The manifest of the snapshot taken before a restore could not be put back")
		}
		if err := fsx.Write(signaturePath, oldSignature, 0o600); err != nil {
			log.Error().Err(err).Str("snapshot", u.undo).Msg("The signature of the snapshot taken before a restore could not be put back")
		}
		return err
	}
	os.Remove(aside)
	u.manifest = &next
	return nil
}

// digestOf returns the SHA-256 of the file at path, hex, and its size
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

// Permissions a file written back gets: those of the file it replaces when there is one, otherwise those it had, never more than its owner
// may write. Credentials for their owner alone
func mode(w writing) fs.FileMode {
	if kindOf(w.entry.Kind) == Secret {
		return 0o600
	}
	if info, err := os.Stat(w.at); err == nil && info.Mode().IsRegular() {
		return info.Mode().Perm()
	}
	m := fs.FileMode(w.entry.Mode) & 0o755
	if m&0o100 == 0 {
		m &^= 0o111
	}
	return m | 0o600
}

// Makes the link a backup holds, why not when it can't: a backup not trusted makes only links that lead inside the part they are in
func link(w writing, trusted bool) string {
	text := w.entry.Link
	if !trusted {
		inside := !filepath.IsAbs(text) && filepath.VolumeName(text) == "" &&
			fsx.Within(filepath.Join(filepath.Dir(w.at), filepath.FromSlash(text)), w.part)
		if !inside {
			return "it is a link that leads outside the backup, which only a trusted backup makes"
		}
	}
	if info, err := os.Lstat(w.at); err == nil {
		if info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
			return "a folder is where the link goes"
		}
		if err := os.Remove(w.at); err != nil {
			return strs.Sentence(err.Error())
		}
	}
	if err := os.Symlink(text, w.at); err != nil {
		return strs.Sentence(err.Error())
	}
	return ""
}
