package backup

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ByPerson is the manifest reason for manually requested snapshots.
const ByPerson = "snapshot"

// Snapshot describes a quick state snapshot directory and its parsed manifest metadata.
type Snapshot struct {
	ID  string
	Dir string
	// Manifest and Signer are populated when readable; Problem describes read/parse failures.
	Manifest *Manifest
	Signer   Signer
	Problem  string
}

// Label returns the snapshot's label from its manifest, or "" if unavailable.
func (s Snapshot) Label() string {
	if s.Manifest != nil {
		return s.Manifest.Label
	}
	return ""
}

// Snapshot creates a quick snapshot of critical state and secrets across all profiles,
// returning its ID or "" if there was nothing to snapshot.
func (b *Backup) Snapshot(ctx context.Context, label string) (string, error) {
	var id string
	err := b.exclusive(ctx, busyWait, func() error {
		var err error
		id, err = b.snapshot(ctx, label, ByPerson, Scope{Shared: true})
		return err
	})
	return id, err
}

// unsafeLabel matches characters disallowed in snapshot directory slugs.
var unsafeLabel = lazyRegexp(`[^a-z0-9._-]+`)

// snapshot creates a quick snapshot for scope while holding the backup lock and returns its ID,
// or "" if scope contains nothing eligible for a quick snapshot.
func (b *Backup) snapshot(ctx context.Context, label, reason string, scope Scope) (string, error) {
	return b.snapshotHeld(ctx, label, reason, scope, nil)
}

// snapshotHeld is snapshot for a caller that holds some of the stores Holders keep whole, or could not hold them: prior names each by
// key with "" or the reason, and the snapshot asks for none of those holds again.
func (b *Backup) snapshotHeld(ctx context.Context, label, reason string, scope Scope, prior map[string]string) (string, error) {
	names := b.present(scope.Profiles)
	if len(scope.Profiles) == 0 {
		all, err := b.named(nil)
		if err != nil {
			return "", err
		}
		// The default profile is always listed, even before its directory exists on a fresh install.
		// Only existing profile directories are snapshotted.
		names = b.present(all)
	}
	if len(names) == 0 && !scope.Shared {
		return "", nil
	}
	parts, err := b.parts(names, scope.Shared)
	if err != nil {
		return "", err
	}
	p := b.plan(parts, quick)
	p.prior = prior
	return b.publish(ctx, label, reason, p)
}

// publish copies p.members into a new snapshot while holding the backup lock and returns its ID,
// or "" when p.members is empty. Older snapshots are pruned unless a database failed or exceeded
// the size limit, or the snapshot is a pre-restore undo point.
func (b *Backup) publish(ctx context.Context, label, reason string, p plan) (string, error) {
	if len(p.members) == 0 {
		return "", nil
	}
	root := b.SnapshotFolder()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	os.Chmod(root, 0o700)
	sweepLeft(root, partialName())
	id := time.Now().UTC().Format(stamp)
	if slug := strings.Trim(unsafeLabel().ReplaceAllString(strings.ToLower(strings.TrimSpace(label)), "-"), "-._"); slug != "" {
		// Cap the ASCII slug at 200 bytes so timestamp and collision suffix stay under 255-byte path limits.
		id += "-" + strs.Head(slug, 200)
	}
	base := id
	for i := 2; fsx.Lexists(filepath.Join(root, id)); i++ {
		id = base + "-" + strconv.Itoa(i)
	}
	staging := filepath.Join(root, "."+id+"."+strconv.Itoa(os.Getpid())+".partial")
	os.RemoveAll(staging)
	if err := os.Mkdir(staging, 0o700); err != nil {
		return "", err
	}
	published := false
	defer func() {
		if !published {
			os.RemoveAll(staging)
		}
	}()
	m := b.manifest(id, reason, strings.TrimSpace(label), p)
	failedDatabase := false
	record := func(x member, entry Entry, problem string) {
		if problem != "" {
			m.Failed = append(m.Failed, x.name+": "+problem)
			failedDatabase = failedDatabase || x.database
			log.Warn().Str("file", x.path).Str("problem", problem).Msg("Failed to add file to snapshot")
			return
		}
		m.Members = append(m.Members, entry)
	}
	done := map[*group]bool{}
	for _, x := range p.members {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if x.held == nil {
			entry, problem := taken(ctx, x, staging)
			record(x, entry, problem)
			continue
		}
		if done[x.held] {
			continue
		}
		// The files of a store a Holder keeps whole are listed again and copied while it is held.
		done[x.held] = true
		fresh, err := p.under(ctx, x.held, func(x member, problem string) error {
			var entry Entry
			if problem == "" {
				entry, problem = taken(ctx, x, staging)
			}
			record(x, entry, problem)
			return nil
		})
		if err != nil {
			return "", err
		}
		m.relisted(fresh)
	}
	// Held stores whose files were all oversized have no entries in p.members; relist them too so m.Skipped/m.Oversized stay accurate.
	for _, key := range slices.Sorted(maps.Keys(p.groups)) {
		h := p.groups[key]
		if done[h] || len(h.skipped) == 0 && !h.oversized {
			continue
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		done[h] = true
		fresh, err := p.under(ctx, h, func(x member, problem string) error {
			var entry Entry
			if problem == "" {
				entry, problem = taken(ctx, x, staging)
			}
			record(x, entry, problem)
			return nil
		})
		if err != nil {
			return "", err
		}
		m.relisted(fresh)
	}
	if len(m.Members) == 0 {
		return "", fmt.Errorf("Failed to back up any files into snapshot: %s", problems(m.Failed))
	}
	manifest, signature, err := b.seal(m)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(staging, manifestName), manifest, 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(staging, signatureName), signature, 0o600); err != nil {
		return "", err
	}
	if err := fsx.Retry(func() error { return os.Rename(staging, filepath.Join(root, id)) }); err != nil {
		return "", err
	}
	published = true
	// Keep older snapshots if this snapshot missed/skipped a database or was created as a pre-restore undo point.
	if !failedDatabase && !m.Oversized && reason != ByRestore {
		b.pruneSnapshots(b.config.GetInt(backupconfig.Snapshots), id)
	}
	log.Info().Str("snapshot", id).Int("files", len(m.Members)).Int("failed", len(m.Failed)).Str("reason", reason).Msg("Created snapshot")
	return id, nil
}

// cover saves existing files at destination paths into the pre-restore snapshot in u using quick-snapshot rules
// so restoring the snapshot can revert them. Each write targets a path outside the icebath folder and its covering part.
// If the restore has not created a snapshot yet, cover creates one under label and records it in out.
func (b *Backup) cover(ctx context.Context, label string, writes []writing, u *putting, out *Outcome) error {
	p := plan{secrets: true, credentials: b.config.Secrets()}
	limit := int64(b.config.GetInt(backupconfig.Largest))
	for _, w := range writes {
		at := filepath.Join(fsx.Resolved(filepath.Dir(w.at)), filepath.Base(w.at))
		info, err := os.Lstat(at)
		if err != nil {
			continue
		}
		name, names := w.own.name, []string(nil)
		if rel, err := filepath.Rel(w.own.dir, at); err != nil || rel != "." {
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			names = strings.Split(filepath.ToSlash(rel), "/")
			name += "/" + filepath.ToSlash(rel)
		}
		if u.manifest != nil && slices.ContainsFunc(u.manifest.Members, func(e Entry) bool { return e.Name == name }) {
			continue
		}
		if x, ok := p.take(w.own, names, at, info, quick, nil, limit, map[string]bool{}); ok {
			x.name = name
			p.members = append(p.members, x)
		}
	}
	if len(p.members) == 0 {
		return nil
	}
	if u.undo == "" {
		id, err := b.publish(ctx, label, ByRestore, p)
		if err != nil {
			return err
		}
		out.Undo, u.undo = id, b.snapshotDir(id)
		if u.manifest, _, err = b.read(folder{dir: u.undo}); err != nil {
			log.Warn().Err(err).Str("snapshot", id).Msg("Pre-restore snapshot is unreadable, skipping live database recopy")
		}
		return nil
	}
	if u.manifest == nil {
		return fmt.Errorf("Snapshot %s cannot be read, so additional files cannot be saved into it.", filepath.Base(u.undo))
	}
	next := *u.manifest
	next.Members, next.Failed = slices.Clone(u.manifest.Members), slices.Clone(u.manifest.Failed)
	next.Skipped, next.Oversized = append(slices.Clone(u.manifest.Skipped), p.skipped...), u.manifest.Oversized || p.oversized
	var added []string
	drop := func() {
		for _, copied := range added {
			sqlitex.Remove(copied)
		}
	}
	for _, x := range p.members {
		if err := ctx.Err(); err != nil {
			drop()
			return err
		}
		entry, problem := taken(ctx, x, u.undo)
		if problem != "" {
			sqlitex.Remove(folder{dir: u.undo}.path(x.name))
			next.Failed = append(next.Failed, x.name+": "+problem)
			log.Warn().Str("file", x.path).Str("problem", problem).Msg("Failed to add file to snapshot")
			continue
		}
		next.Members = append(next.Members, entry)
		added = append(added, folder{dir: u.undo}.path(x.name))
	}
	if len(added) == 0 {
		return fmt.Errorf("Failed to back up any files into snapshot %s: %s", filepath.Base(u.undo),
			problems(next.Failed[len(u.manifest.Failed):]))
	}
	manifest, signature, err := b.seal(&next)
	if err != nil {
		drop()
		return err
	}
	manifestPath, signaturePath := filepath.Join(u.undo, manifestName), filepath.Join(u.undo, signatureName)
	oldManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		drop()
		return err
	}
	if err := fsx.Write(manifestPath, manifest, 0o600); err != nil {
		drop()
		return err
	}
	if err := fsx.Write(signaturePath, signature, 0o600); err != nil {
		drop()
		if err := fsx.Write(manifestPath, oldManifest, 0o600); err != nil {
			log.Error().Err(err).Str("snapshot", u.undo).Msg("Failed to restore manifest in pre-restore snapshot")
		}
		return err
	}
	u.manifest = &next
	log.Info().Str("snapshot", filepath.Base(u.undo)).Int("files", len(added)).
		Msg("Saved files outside the icebath folder into pre-restore snapshot")
	return nil
}

// taken copies a single member into staging with 0600 permissions, returning any non-fatal skip reason.
func taken(ctx context.Context, x member, staging string) (Entry, string) {
	entry := Entry{Name: x.name, Mode: uint32(x.mode), Kind: x.kind.String(), Database: x.database, Title: x.title, Mixed: x.mixed,
		Link: x.link}
	if info, err := os.Lstat(x.path); err == nil {
		entry.Modified = info.ModTime().UTC()
	}
	to := filepath.Join(staging, filepath.FromSlash(x.name))
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return Entry{}, strs.Sentence(err.Error())
	}
	from := x.path
	if x.link != "" {
		if err := os.WriteFile(to, []byte(x.link), 0o600); err != nil {
			return Entry{}, strs.Sentence(err.Error())
		}
		sum := sha256.Sum256([]byte(x.link))
		entry.Digest = fmt.Sprintf("%x", sum)
		return entry, ""
	}
	if x.database {
		if err := sqlitex.Copy(ctx, x.path, to, copyWait); err != nil {
			return Entry{}, strs.Sentence(err.Error())
		}
		from = to
	}
	digest := sha256.New()
	if from == to {
		in, err := os.Open(to)
		if err != nil {
			return Entry{}, strs.Sentence(err.Error())
		}
		n, err := io.Copy(digest, in)
		in.Close()
		if err != nil {
			return Entry{}, strs.Sentence(err.Error())
		}
		entry.Size, entry.Digest = n, hexOf(digest)
		return entry, ""
	}
	in, err := os.Open(from)
	if err != nil {
		return Entry{}, strs.Sentence(err.Error())
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Entry{}, strs.Sentence(err.Error())
	}
	n, err := io.Copy(io.MultiWriter(out, digest), in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(to)
		return Entry{}, strs.Sentence(err.Error())
	}
	entry.Size, entry.Digest = n, hexOf(digest)
	return entry, ""
}

// Snapshots lists all quick snapshots in the snapshot directory, newest first.
func (b *Backup) Snapshots() ([]Snapshot, error) {
	entries, err := os.ReadDir(b.SnapshotFolder())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		s := Snapshot{ID: entry.Name(), Dir: filepath.Join(b.SnapshotFolder(), entry.Name())}
		src := folder{dir: s.Dir}
		if s.Manifest, s.Signer, err = b.read(src); err != nil {
			s.Problem = strs.Sentence(err.Error())
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, c Snapshot) int { return strings.Compare(c.ID, a.ID) })
	return out, nil
}

// FindSnapshot resolves a snapshot directory by snapshot ID or 1-based list index.
func (b *Backup) FindSnapshot(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("Specify a snapshot ID or its number in the snapshot list.")
	}
	if n, err := strconv.Atoi(name); err == nil {
		snapshots, err := b.Snapshots()
		if err != nil {
			return "", err
		}
		if n < 1 || n > len(snapshots) {
			return "", fmt.Errorf("Snapshot #%d not found. The list contains %s.", n, strs.Count(len(snapshots), "snapshot"))
		}
		return snapshots[n-1].Dir, nil
	}
	dir := b.snapshotDir(name)
	if dir == "" {
		return "", fmt.Errorf("Snapshot %s not found. Run /snapshot list to see available snapshots.", strs.Typed(name))
	}
	return dir, nil
}

// Earlier reads and checksum-verifies a single profile file from snapshot id (for example, .env for import undo).
func (b *Backup) Earlier(id, profile, rel string) ([]byte, error) {
	dir := b.snapshotDir(id)
	if dir == "" {
		return nil, fmt.Errorf("Snapshot %s not found.", id)
	}
	manifest, _, err := b.read(folder{dir: dir})
	if err != nil {
		return nil, err
	}
	name := profilesPart + "/" + profile + "/" + rel
	at := slices.IndexFunc(manifest.Members, func(e Entry) bool { return e.Name == name })
	if at < 0 {
		return nil, fs.ErrNotExist
	}
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		return nil, err
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != manifest.Members[at].Digest {
		return nil, fmt.Errorf("The copy of %s in snapshot %s failed checksum verification.", rel, id)
	}
	return data, nil
}

// pruneSnapshots deletes the oldest snapshots beyond keep, sparing spare, and returns the deleted count.
func (b *Backup) pruneSnapshots(keep int, spare string) int {
	if keep <= 0 {
		return 0
	}
	snapshots, err := b.Snapshots()
	if err != nil {
		return 0
	}
	removed, kept := 0, 0
	for _, s := range snapshots {
		if kept < keep || s.ID == spare {
			kept++
			continue
		}
		if err := os.RemoveAll(s.Dir); err != nil {
			log.Warn().Str("snapshot", s.ID).Err(err).Msg("Failed to remove old snapshot")
			continue
		}
		removed++
	}
	return removed
}

// PruneSnapshots deletes older snapshots beyond keep (or the configured retention when keep <= 0).
func (b *Backup) PruneSnapshots(ctx context.Context, keep int) (int, error) {
	if keep <= 0 {
		keep = b.config.GetInt(backupconfig.Snapshots)
	}
	removed := 0
	err := b.exclusive(ctx, busyWait, func() error {
		removed = b.pruneSnapshots(keep, "")
		return nil
	})
	return removed, err
}

// RemoveSnapshot deletes the snapshot directory at dir after verifying it resides inside SnapshotFolder.
func (b *Backup) RemoveSnapshot(ctx context.Context, dir string) error {
	return b.exclusive(ctx, busyWait, func() error {
		if !fsx.Below(fsx.Resolved(dir), fsx.Resolved(b.SnapshotFolder())) {
			return fmt.Errorf("%s is not a snapshot from this installation.", dir)
		}
		return os.RemoveAll(dir)
	})
}
