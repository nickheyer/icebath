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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Why a quick snapshot was taken when a user asked for it
const ByPerson = "snapshot"

// A quick snapshot as a list shows it
type Snapshot struct {
	ID  string
	Dir string
	// What it holds and who signed it, nil with the reason it does not read
	Manifest *Manifest
	Signer   Signer
	Problem  string
}

// Label as the snapshot's manifest names it
func (s Snapshot) Label() string {
	if s.Manifest != nil {
		return s.Manifest.Label
	}
	return ""
}

// Takes a quick snapshot of what every profile and what they share can't work without, under the label a user gave it: its id, empty
// when there was nothing to take
func (b *Backup) Snapshot(ctx context.Context, label string) (string, error) {
	var id string
	err := b.exclusive(ctx, busyWait, func() error {
		var err error
		id, err = b.snapshot(ctx, label, ByPerson, Scope{Shared: true})
		return err
	})
	return id, err
}

// Words of a label that may stand in the name of a snapshot's folder
var unsafeLabel = regexp.MustCompile(`[^a-z0-9._-]+`)

// snapshot takes a quick snapshot of the scope while the backup lock is held: every profile when the scope is empty, and their shared data
// when the scope asks for it. It returns the snapshot's id, empty when there was nothing to save, and fails only when nothing could be
// written. The oldest snapshots past the kept count are removed, unless this snapshot missed a database.
func (b *Backup) snapshot(ctx context.Context, label, reason string, scope Scope) (string, error) {
	names := b.present(scope.Profiles)
	if len(scope.Profiles) == 0 {
		all, err := b.named(nil)
		if err != nil {
			return "", err
		}
		names = all
	}
	if len(names) == 0 && !scope.Shared {
		return "", nil
	}
	parts, err := b.parts(names, scope.Shared)
	if err != nil {
		return "", err
	}
	p := b.plan(parts, quick)
	if len(p.members) == 0 {
		return "", nil
	}
	root := b.SnapshotFolder()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	os.Chmod(root, 0o700)
	sweepLeft(root, partialName)
	id := time.Now().UTC().Format(stamp)
	if slug := strings.Trim(unsafeLabel.ReplaceAllString(strings.ToLower(strings.TrimSpace(label)), "-"), "-._"); slug != "" {
		// The id is the snapshot's folder name, which a file system limits to 255 bytes. The slug has only ASCII characters and keeps 200
		// of them, which leaves room for the time stamp and the number that tells two snapshots with one label apart.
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
	for _, x := range p.members {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		entry, problem := taken(ctx, x, staging)
		if problem != "" {
			m.Failed = append(m.Failed, x.name+": "+problem)
			failedDatabase = failedDatabase || x.database
			log.Warn().Str("file", x.path).Str("problem", problem).Msg("A file could not be taken into a snapshot")
			continue
		}
		m.Members = append(m.Members, entry)
	}
	if len(m.Members) == 0 {
		return "", fmt.Errorf("Nothing could be taken into the snapshot: %s", problems(m.Failed))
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
	// The older snapshots are what a user goes back to when this one missed a database, so none of them goes then. Nor while a restore
	// reads the one it writes back, which may be the oldest, the next snapshot pruning them
	if !failedDatabase && !p.oversized && reason != ByRestore {
		b.pruneSnapshots(b.config.GetInt(backupconfig.Snapshots), id)
	}
	log.Info().Str("snapshot", id).Int("files", len(m.Members)).Int("failed", len(m.Failed)).Str("reason", reason).Msg("Took a snapshot")
	return id, nil
}

// Copies one member into the folder of a snapshot: a database through a copy SQLite takes, a link as a file of its text, any other file
// as it is, each for its owner alone. Why it could not be, empty when it was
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

// Every quick snapshot, the newest first, each with its manifest read. One whose manifest does not read is listed with why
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

// Folder of the snapshot a user names: by its id, or by its place in the list from one, the newest first
func (b *Backup) FindSnapshot(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("Give the snapshot's id or its number in the snapshot list.")
	}
	if n, err := strconv.Atoi(name); err == nil {
		snapshots, err := b.Snapshots()
		if err != nil {
			return "", err
		}
		if n < 1 || n > len(snapshots) {
			return "", fmt.Errorf("There is no snapshot number %d. The list has %s.", n, strs.Count(len(snapshots), "snapshot"))
		}
		return snapshots[n-1].Dir, nil
	}
	dir := b.snapshotDir(name)
	if dir == "" {
		return "", fmt.Errorf("There is no snapshot %s. /snapshot list shows them.", strs.Typed(name))
	}
	return dir, nil
}

// One file of a profile as the snapshot of the id holds it, rel slash separated below the profile's folder, such as the .env an undo of an
// import reads the keys it replaced from. Refused when the snapshot holds none of it or holds another than its manifest says
func (b *Backup) Earlier(id, profile, rel string) ([]byte, error) {
	dir := b.snapshotDir(id)
	if dir == "" {
		return nil, fmt.Errorf("There is no snapshot %s.", id)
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
		return nil, fmt.Errorf("The copy of %s in the snapshot %s is not what the snapshot took.", rel, id)
	}
	return data, nil
}

// Removes the oldest snapshots past keep, never the one named: how many went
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
			log.Warn().Str("snapshot", s.ID).Err(err).Msg("An old snapshot could not be removed")
			continue
		}
		removed++
	}
	return removed
}

// Removes the oldest snapshots past keep, as many as the settings keep for none: how many went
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

// Removes the snapshot of the folder
func (b *Backup) RemoveSnapshot(ctx context.Context, dir string) error {
	return b.exclusive(ctx, busyWait, func() error {
		if !fsx.Below(fsx.Resolved(dir), fsx.Resolved(b.SnapshotFolder())) {
			return fmt.Errorf("%s is not a snapshot from this installation.", dir)
		}
		return os.RemoveAll(dir)
	})
}
