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
	"github.com/nickheyer/icebath/v2/internal/profile"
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
		names, err := profile.Names(b.config)
		if err != nil {
			return out, err
		}
		held = strs.Unique(append(held, names...))
	}
	windows, err := b.profiles.Hold(held, profile.Asking{Window: r.Window, Others: r.Others}, func() error {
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

// Writes the members back while the profiles are held: a snapshot of what it writes over first, the features that hold their files let
// go of them, every member written, then every icebath of this computer told to take them up again
func (b *Backup) putBack(ctx context.Context, src source, m *Manifest, writes []writing, scope Scope, progress Progress, out *Outcome) error {
	progress("Taking a snapshot of what the restore writes over...", -1, -1)
	undo, err := b.snapshot(ctx, "before restoring "+m.ID, ByRestore, scope)
	if err != nil {
		return fmt.Errorf("A snapshot of what the restore writes over could not be taken, so nothing was restored: %s", strs.Sentence(err.Error()))
	}
	out.Undo = undo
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
		if why := b.put(ctx, src, w, trusted, !m.Secrets); why != "" {
			out.Failed = append(out.Failed, w.entry.Name+": "+why)
			continue
		}
		out.Written++
	}
	progress("", len(writes), len(writes))
	after := b.counts(ctx, writes)
	for name, was := range before {
		if now, ok := after[name]; ok && now.n < was.n {
			out.Fewer = append(out.Fewer, fmt.Sprintf("%s has %s now, %s before.", name, strs.Count(int(now.n), strs.Singular(now.what)),
				strs.Thousands(was.n)))
		}
	}
	slices.Sort(out.Fewer)
	log.Info().Str("backup", m.ID).Int("written", out.Written).Int("failed", len(out.Failed)).Strs("profiles", scope.Profiles).
		Bool("shared", scope.Shared).Msg("Restored a backup")
	return nil
}

// How many records a store holds, and what they are
type tally struct {
	n    int64
	what string
}

// Records each database the restore writes holds now, by its member, as the features that count them count
func (b *Backup) counts(ctx context.Context, writes []writing) map[string]tally {
	counters := capable[Counter](&b.Registry)
	out := map[string]tally{}
	if len(counters) == 0 {
		return out
	}
	for _, w := range writes {
		if !w.entry.Database || !fsx.IsFile(w.at) {
			continue
		}
		_, at := b.placed(w.entry)
		for _, counter := range counters {
			if n, what, ok := counter.Count(ctx, at, w.at); ok {
				out[w.entry.Name] = tally{n: n, what: what}
				break
			}
		}
	}
	return out
}

// put writes one member over its location and returns why it failed, empty when it succeeded: a database into the file in use through
// SQLite, a link when it stays in its part or the backup is trusted, a file from a backup without keys with the current file's
// credentials restored, and any other file through a temporary file beside it that replaces it.
func (b *Backup) put(ctx context.Context, src source, w writing, trusted, bare bool) string {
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
	defer os.Remove(stagedPath)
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
		if err := sqlitex.Restore(ctx, stagedPath, w.at, 30*time.Second); err != nil {
			return strs.Sentence(err.Error())
		}
		sqlitex.Remove(stagedPath)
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
