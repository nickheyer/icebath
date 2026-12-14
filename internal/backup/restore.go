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
	// Others permits overwriting files while other terminals have the target profiles active.
	Others bool
	// Window identifies the requesting terminal so it is excluded from active-window checks.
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
	// Kept lists excluded local files; Failed lists members that failed to restore.
	Kept   []string
	Failed []string
	// Undo is the pre-restore snapshot ID created before modifying files.
	Undo string
	// Fewer lists warnings for databases with decreased record counts after restore.
	Fewer []string
	// Windows is the count of active terminals blocking the restore until Others is set.
	Windows int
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
	return "This backup was signed by another installation (key " + e.Key + "). Restore it only if you created it there, and confirm to " +
		"continue. Add the key to Trusted keys in /settings to restore without asking."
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
	trusted := signer >= Trusted
	writes, kept, scope, err := b.writings(m, r, trusted)
	if err != nil {
		return out, err
	}
	out.Scope, out.Kept = scope, kept
	if len(writes) == 0 {
		return out, errors.New("The backup contains none of the requested parts; nothing was restored.")
	}
	// Verify every member checksum and database integrity before modifying any files.
	progress("Checking backup...", 0, len(writes))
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
		if problem := b.checkFor(ctx, src, w.entry, w.profile, scratch); problem != "" {
			damaged = append(damaged, problem)
		}
	}
	if len(damaged) > 0 {
		return out, errors.New("The backup is damaged; nothing was restored. " + problems(damaged))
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
func (b *Backup) writings(m *Manifest, r Restoring, trusted bool) ([]writing, []string, Scope, error) {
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
	// Load local Never/passing and external Kept rules for target and existing profiles so local-only files are preserved.
	ruleProfiles := slices.Clone(scope.Profiles)
	if existingNames, err := b.profileNames(); err == nil {
		ruleProfiles = strs.Unique(append(ruleProfiles, existingNames...))
	}
	parts := map[string]*part{}
	var outside []*part
	for _, p := range b.buildParts(ruleProfiles, true) {
		parts[p.name] = p
		if strings.HasPrefix(p.name, homePart+"/") || strings.HasPrefix(p.name, rootPart+"/") {
			outside = append(outside, p)
		}
	}
	var out []writing
	var kept []string
	seen := map[string]bool{}
	for _, e := range m.Members {
		if seen[e.Name] {
			return nil, nil, Scope{}, fmt.Errorf("Backup manifest lists duplicate member %q; nothing was restored.", e.Name)
		}
		seen[e.Name] = true
		w := writing{entry: e}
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
				return nil, nil, Scope{}, fmt.Errorf("Invalid profile name %q in backup member %s; nothing was restored.", name, e.Name)
			}
			if !slices.Contains(asked, name) {
				continue
			}
			w.profile = target(name)
			if !config.Named(w.profile) {
				return nil, nil, Scope{}, fmt.Errorf("Invalid target profile name %q; nothing was restored.", w.profile)
			}
			rel, w.part, w.own = rest, b.config.ProfileDir(w.profile), parts[profilesPart+"/"+w.profile]
		default:
			at, ok := outsidePath(e.Name)
			if !ok {
				return nil, nil, Scope{}, fmt.Errorf("Invalid external member path %s; nothing was restored.", e.Name)
			}
			if r.Alone {
				continue
			}
			own, allowed := b.allowedOutside(outside, at)
			if !trusted || !allowed {
				return nil, nil, Scope{}, fmt.Errorf("Refusing to restore external host path %s from an untrusted or unregistered backup entry.", e.Name)
			}
			cleanAt := fsx.Resolved(at)
			relOutside := ""
			if cleanAt != own.dir {
				if relPath, err := filepath.Rel(own.dir, cleanAt); err == nil {
					relOutside = filepath.ToSlash(relPath)
				}
			}
			if passing(filepath.Base(at), 0) || (relOutside != "" && keepsOwn(own, relOutside)) {
				kept = append(kept, e.Name+": preserved local file")
				continue
			}
			w.at, w.part, w.own = at, own.dir, own
			if cleanAt == own.dir {
				w.part = filepath.Dir(own.dir)
			}
			out = append(out, w)
			continue
		}
		local := filepath.FromSlash(rel)
		if rel == "" || rel == "." || !filepath.IsLocal(local) {
			return nil, nil, Scope{}, fmt.Errorf("Invalid member path %s escapes its backup root; nothing was restored.", e.Name)
		}
		if keepsOwn(w.own, rel) {
			kept = append(kept, e.Name+": preserved local file")
			continue
		}
		w.at = filepath.Join(w.part, local)
		out = append(out, w)
	}
	return out, kept, scope, nil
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

// keepsOwn reports whether rel should not be overwritten on restore (ephemeral files or Never rules).
func keepsOwn(p *part, rel string) bool {
	rel = strings.Trim(filepath.ToSlash(rel), "/")
	if rel == "" || rel == "." {
		return false
	}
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

// room checks whether target volumes have sufficient free space for net size growth plus staging the largest file.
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
			return fmt.Sprintf("Restoring requires %s of free space in %s (%s available); nothing was restored. Free up space and try again.",
				strs.Size(float64(v.need+v.largest)), dir, strs.Size(float64(free)))
		}
	}
	return ""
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
}

// putBack creates a pre-restore snapshot, releases open handles, writes all members, and notifies processes to reload.
func (b *Backup) putBack(ctx context.Context, src source, m *Manifest, writes []writing, scope Scope, progress Progress, out *Outcome) error {
	progress("Taking pre-restore snapshot...", -1, -1)
	undo, err := b.snapshot(ctx, "before restoring "+m.ID, ByRestore, scope)
	if err != nil {
		return fmt.Errorf("Failed to take pre-restore snapshot; nothing was restored: %s", strs.Sentence(err.Error()))
	}
	out.Undo = undo
	u := &putting{undo: b.snapshotDir(undo), after: map[string][]Tally{}}
	if u.undo != "" {
		if u.manifest, _, err = b.read(folder{dir: u.undo}); err != nil {
			log.Warn().Err(err).Str("snapshot", undo).Msg("Pre-restore snapshot is unreadable; skipping live database recopy")
		}
	}
	if err := b.release(scope); err != nil {
		log.Warn().Err(err).Msg("Feature failed to release files before restore; it will reload afterwards")
	}
	defer func() {
		b.restored(scope)
		b.markRestored(scope)
	}()
	trusted := out.Signer >= Trusted
	// Clean up temporary files left by any previously interrupted restore in target directories.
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
		Bool("shared", scope.Shared).Msg("Restored backup")
	return nil
}

// counts returns pre-restore record tallies for existing destination databases.
func (b *Backup) counts(ctx context.Context, writes []writing) map[string][]Tally {
	out := map[string][]Tally{}
	for _, w := range writes {
		if !w.entry.Database || !fsx.IsFile(w.at) {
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
	return fmt.Sprintf("%s has %s now, %s before.", name, strs.And(nows), strs.And(befores))
}

// put extracts and installs a single backup member, returning an error description or "" on success.
func (b *Backup) put(ctx context.Context, src source, w writing, trusted, bare bool, u *putting) string {
	// A link an earlier member made may redirect a later member outside the part directory or onto a protected Never file.
	resolvedDir := fsx.Resolved(filepath.Dir(w.at))
	resolvedPart := fsx.Resolved(w.part)
	if !trusted && !fsx.Within(resolvedDir, resolvedPart) {
		return "destination passes through a link that leads outside the backup directory (only allowed for trusted backups)"
	}
	resolvedAt := filepath.Join(resolvedDir, filepath.Base(w.at))
	if relResolved, err := filepath.Rel(resolvedPart, resolvedAt); err == nil && relResolved != "." && filepath.IsLocal(relResolved) {
		if keepsOwn(w.own, filepath.ToSlash(relResolved)) {
			return "destination resolves through a link to a protected local file"
		}
	}
	if info, err := os.Lstat(resolvedAt); err == nil && info.Mode()&os.ModeSymlink != 0 {
		targetAt := fsx.Resolved(resolvedAt)
		if relTarget, err := filepath.Rel(resolvedPart, targetAt); err == nil && relTarget != "." && filepath.IsLocal(relTarget) {
			if keepsOwn(w.own, filepath.ToSlash(relTarget)) && (trusted && w.entry.Link == "" && !w.entry.Database) {
				return "destination resolves through a link to a protected local file"
			}
		}
		if w.entry.Link == "" && (!trusted || w.entry.Database) {
			if err := os.Remove(resolvedAt); err != nil {
				return strs.Sentence(err.Error())
			}
		}
	}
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
	// Cap the staged filename prefix to 50 chars so PID and random suffix stay under 255-byte filesystem limits.
	staged, err := os.CreateTemp(filepath.Dir(w.at), "."+strs.Head(filepath.Base(w.at), 50)+"."+strconv.Itoa(os.Getpid())+"-*.restore")
	if err != nil {
		return strs.Sentence(err.Error())
	}
	stagedPath := staged.Name()
	// Remove SQLite sidecar files created alongside the staged copy.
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
		return "checksum mismatch after backup verification"
	}
	// Rekey non-database mixed files with live credentials when restoring a secret-free backup.
	if bare && w.entry.Mixed && !w.entry.Database && fsx.IsFile(w.at) {
		live, err := os.ReadFile(w.at)
		if err != nil {
			return strs.Sentence(err.Error())
		}
		data, err := os.ReadFile(stagedPath)
		if err != nil {
			return strs.Sentence(err.Error())
		}
		cfg, at := b.placedFor(w.entry, w.profile)
		for _, scrubber := range capable[Scrubber](&b.Registry) {
			data = scrubber.Rekey(cfg, at, data, live)
		}
		if err := os.WriteFile(stagedPath, data, 0o600); err != nil {
			return strs.Sentence(err.Error())
		}
	}
	if w.entry.Database {
		if info, err := os.Lstat(w.at); err == nil && info.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(w.at); err != nil {
				return strs.Sentence(err.Error())
			}
		}
		cfg, at := b.placedFor(w.entry, w.profile)
		// Count records from the staged copy before live processes can modify the restored file.
		written, counted := b.tally(ctx, at, stagedPath)
		if err := b.restoreDatabaseFor(ctx, cfg, at, stagedPath, w.at, func() error { return b.retake(ctx, u, w.at) }); err != nil {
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
		return "destination path is a directory"
	}
	if err := fsx.Retry(func() error { return os.Rename(stagedPath, w.at) }); err != nil {
		return strs.Sentence(err.Error())
	}
	if !w.entry.Modified.IsZero() {
		os.Chtimes(w.at, w.entry.Modified, w.entry.Modified)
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
			log.Warn().Err(err).Str("database", live).Msg("Failed to recopy damaged database into pre-restore snapshot; keeping initial snapshot copy")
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
			log.Error().Err(err).Str("snapshot", u.undo).Str("copy", aside).Msg("Failed to restore previous snapshot copy after recopy error; " +
				"leaving backup copy beside target")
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
	if info, err := os.Stat(w.at); err == nil && info.Mode().IsRegular() {
		return info.Mode().Perm()
	}
	m := fs.FileMode(w.entry.Mode) & 0o755
	if m&0o100 == 0 {
		m &^= 0o111
	}
	return m | 0o600
}

// link recreates a symlink member, confining untrusted backups to targets inside the part directory. The target is judged from the
// folder the link really lands in, so a chain of links an earlier member made cannot carry a relative target out of the part.
func link(w writing, trusted bool) string {
	text := w.entry.Link
	if !trusted {
		resolvedDir := fsx.Resolved(filepath.Dir(w.at))
		resolvedPart := fsx.Resolved(w.part)
		resolvedTarget := fsx.Resolved(filepath.Join(resolvedDir, filepath.FromSlash(text)))
		inside := !filepath.IsAbs(text) && filepath.VolumeName(text) == "" && fsx.Within(resolvedTarget, resolvedPart)
		if !inside {
			return "symlink target escapes backup directory (only allowed for trusted backups)"
		}
		if relTarget, err := filepath.Rel(resolvedPart, resolvedTarget); err == nil && relTarget != "." && filepath.IsLocal(relTarget) {
			if keepsOwn(w.own, filepath.ToSlash(relTarget)) {
				return "symlink target points to a protected local file"
			}
		}
	}
	if info, err := os.Lstat(w.at); err == nil {
		if info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
			return "destination path is a directory"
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
