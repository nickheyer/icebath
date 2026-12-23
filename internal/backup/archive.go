package backup

import (
	"archive/zip"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Backup creation reasons recorded in manifests and archive filename prefixes.
const (
	ByHand     = "hand"
	BySchedule = "schedule"
	ByUpdate   = "update"
	ByRestore  = "restore"
)

// Archive filename prefixes keyed by backup reason.
var prefixes = sync.OnceValue(func() map[string]string {
	return map[string]string{ByHand: "icebath-backup-", BySchedule: "scheduled-", ByUpdate: "pre-update-"}
})

// copyWait bounds how long SQLite backup waits for active writers.
const copyWait = 10 * time.Second

// Ask configures which profiles, shared state, and secrets to include in a backup archive and where to write it.
type Ask struct {
	// Profiles to include; empty backs up all profiles.
	Profiles []string
	// Alone excludes shared data and external paths for portable single-profile exports.
	Alone bool
	// Bare excludes secrets and scrubs mixed files regardless of config settings.
	Bare bool
	// Output specifies a destination file or directory; empty uses the configured archive folder.
	Output string
}

// Progress receives status messages and file completion counts during backup or restore operations.
// Negative done/total values indicate a status update without changing the progress bar counts.
type Progress func(line string, done, total int)

// quiet is a no-op Progress callback.
func quiet(string, int, int) {}

// Made describes a completed backup archive.
type Made struct {
	Path     string
	Manifest *Manifest
	// Size is the archive file size in bytes.
	Size int64
	// Pruned lists older archives removed by retention policy.
	Pruned []string
}

// Incomplete reports whether any files failed to back up and were omitted from the archive.
func (m Made) Incomplete() bool {
	return len(m.Manifest.Failed) > 0
}

// Create writes a full signed backup archive for a manual request.
func (b *Backup) Create(ctx context.Context, ask Ask, progress Progress) (Made, error) {
	// Check tooling permissions before acquiring the lock so refused requests do not block or report ErrBusy.
	if err := b.config.FileTooling("Backup"); err != nil {
		return Made{}, err
	}
	var made Made
	err := b.exclusive(ctx, busyWait, func() error {
		var err error
		made, err = b.create(ctx, ask, ByHand, archive, progress)
		return err
	})
	return made, err
}

// create writes the archive while holding the backup lock, then prunes older archives for reason.
func (b *Backup) create(ctx context.Context, ask Ask, reason string, why purpose, progress Progress) (Made, error) {
	if err := b.config.FileTooling("Backup"); err != nil {
		return Made{}, err
	}
	if progress == nil {
		progress = quiet
	}
	names, err := b.named(ask.Profiles)
	if err != nil {
		return Made{}, err
	}
	parts, err := b.parts(names, !ask.Alone)
	if err != nil {
		return Made{}, err
	}
	progress("Scanning backup files...", 0, 0)
	p := b.plan(parts, why)
	if ask.Bare {
		p.secrets = false
		p.members = slices.DeleteFunc(p.members, func(m member) bool { return m.kind == Secret })
	}
	out, err := b.output(ask.Output, reason)
	if err != nil {
		return Made{}, err
	}
	id := strings.TrimSuffix(filepath.Base(out), ".zip")
	m := b.manifest(id, reason, "", p)
	if err := b.write(ctx, out, m, &p, progress); err != nil {
		return Made{}, err
	}
	made := Made{Path: out, Manifest: m}
	if info, err := os.Stat(out); err == nil {
		made.Size = info.Size()
	}
	keep := map[string]string{ByHand: backupconfig.Keep, BySchedule: backupconfig.ScheduleKeep, ByUpdate: backupconfig.UpdateKeep}[reason]
	// Only prune older archives in the managed folder after a complete backup.
	if keep != "" && !made.Incomplete() && filepath.Dir(out) == b.Folder() {
		made.Pruned = b.prune(reason, b.config.GetInt(keep), out)
	}
	log.Info().Str("archive", out).Int("files", len(m.Members)).Int64("bytes", made.Size).Int("failed", len(m.Failed)).
		Str("reason", reason).Msg("Created backup archive")
	return made, nil
}

// output resolves a unique destination .zip path for the archive.
func (b *Backup) output(asked, reason string) (string, error) {
	name := prefixes()[cmp.Or(reason, ByHand)] + time.Now().UTC().Format(stamp) + ".zip"
	out := filepath.Join(b.Folder(), name)
	if asked = strings.TrimSpace(asked); asked != "" {
		out = fsx.ExpandHome(asked)
		if !filepath.IsAbs(out) {
			return "", fmt.Errorf("%s is not an absolute path. Start it with / or ~.", asked)
		}
		if fsx.IsDir(out) || strings.HasSuffix(asked, "/") || strings.HasSuffix(asked, string(filepath.Separator)) {
			out = filepath.Join(out, name)
		} else if !strings.EqualFold(filepath.Ext(out), ".zip") {
			out += ".zip"
		}
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
		return "", fmt.Errorf("Cannot create folder %s: %s", filepath.Dir(out), strs.Sentence(err.Error()))
	}
	// Disambiguate collisions within the same second.
	base := strings.TrimSuffix(out, ".zip")
	for i := 2; fsx.Lexists(out); i++ {
		out = base + "-" + strconv.Itoa(i) + ".zip"
	}
	return out, nil
}

// stamp formats UTC timestamps in backup filenames for chronological sorting.
const stamp = "20060102-150405"

// write streams the members of p and the signed manifest to a 0600 temporary file before renaming to out. The files of a store a
// Holder keeps whole are copied together while it is held (addHeld). Unreadable individual members are recorded in m.Failed and skipped.
func (b *Backup) write(ctx context.Context, out string, m *Manifest, p *plan, progress Progress) (err error) {
	dir, mine := filepath.Dir(out), ".icebath-backup-"+strconv.Itoa(os.Getpid())+"-"
	sweepLeft(dir, archiveName(), stageName())
	partial := filepath.Join(dir, mine+filepath.Base(out)+".partial")
	file, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("Cannot write archive to %s: %s", dir, strs.Sentence(err.Error()))
	}
	defer func() {
		if err != nil {
			file.Close()
			os.Remove(partial)
		}
	}()
	staging, err := os.MkdirTemp(dir, mine+"stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	zw := zip.NewWriter(file)
	total := len(p.members)
	done := map[*group]bool{}
	for i, x := range p.members {
		if err := ctx.Err(); err != nil {
			return err
		}
		if x.held != nil && done[x.held] {
			continue
		}
		progress("", i, total)
		if x.held != nil {
			done[x.held] = true
			if err := b.addHeld(ctx, zw, m, p, x.held, staging, func(n int) { progress("", min(i+n, total), total) }, progress); err != nil {
				return err
			}
			continue
		}
		entry, problem, err := b.add(ctx, zw, x, staging, !m.Secrets, progress)
		if err != nil {
			return err
		}
		if problem != "" {
			m.Failed = append(m.Failed, x.name+": "+problem)
			progress("Skipped "+x.name+": "+problem, i+1, total)
			continue
		}
		m.Members = append(m.Members, entry)
	}
	// Held stores whose files were all oversized have no entries in p.members; relist them too so m.Skipped/m.Oversized stay accurate.
	for _, key := range slices.Sorted(maps.Keys(p.groups)) {
		h := p.groups[key]
		if done[h] || len(h.skipped) == 0 && !h.oversized {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		done[h] = true
		if err := b.addHeld(ctx, zw, m, p, h, staging, func(int) {}, progress); err != nil {
			return err
		}
	}
	progress("", total, total)
	manifest, signature, err := b.seal(m)
	if err != nil {
		return err
	}
	for name, data := range map[string][]byte{manifestName: manifest, signatureName: signature} {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: m.Made})
		if err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return fsx.Retry(func() error { return os.Rename(partial, out) })
}

// addHeld writes the files of the store h, from p, into zw. It copies them into staging while it holds the store, so the archive has
// them as they were together at one moment, and compresses the copies once it has let the store go, so the store's own work waits only
// for the copying. written reports how many of the files p listed in the store are written so far.
func (b *Backup) addHeld(ctx context.Context, zw *zip.Writer, m *Manifest, p *plan, h *group, staging string, written func(n int),
	progress Progress) error {
	listed := 0
	for _, x := range p.members {
		if x.held == h {
			listed++
		}
	}
	progress("Copying "+cmp.Or(h.keeper.kept.Title, h.keeper.kept.Path)+"...", -1, -1)
	var copied []member
	defer func() {
		for _, x := range copied {
			if x.staged != "" {
				sqlitex.Remove(x.staged)
			}
		}
	}()
	// An archive skips no file for its size, so listing the store again finds none to leave out.
	if _, err := p.under(ctx, h, func(x member, problem string) error {
		if problem == "" {
			var err error
			if x, problem, err = stage(ctx, x, stagedCopy(staging, len(copied))); err != nil {
				return err
			}
		}
		if problem != "" {
			m.Failed = append(m.Failed, x.name+": "+problem)
			progress("Skipped "+x.name+": "+problem, -1, -1)
			return nil
		}
		copied = append(copied, x)
		return nil
	}); err != nil {
		return err
	}
	for i, x := range copied {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry, problem, err := b.add(ctx, zw, x, staging, !m.Secrets, progress)
		if err != nil {
			return err
		}
		written(min(i+1, listed))
		if problem != "" {
			m.Failed = append(m.Failed, x.name+": "+problem)
			progress("Skipped "+x.name+": "+problem, -1, -1)
			continue
		}
		m.Members = append(m.Members, entry)
	}
	return nil
}

// add writes a single member (symlink, scrubbed mixed file, SQLite database copy, or regular file) into zw, read from its staged copy
// when it has one. Unreadable members return a non-empty skip reason; fatal archive errors return a non-nil error.
func (b *Backup) add(ctx context.Context, zw *zip.Writer, x member, staging string, bare bool, progress Progress) (Entry, string, error) {
	entry := Entry{Name: x.name, Mode: uint32(x.mode), Kind: x.kind.String(), Database: x.database, Title: x.title, Mixed: x.mixed,
		Link: x.link}
	header := &zip.FileHeader{Name: x.name, Method: zip.Deflate}
	from := x.path
	if x.staged != "" {
		from = x.staged
	}
	if info, err := os.Lstat(from); err == nil {
		entry.Modified, header.Modified = info.ModTime().UTC(), info.ModTime()
	}
	if x.link != "" {
		header.SetMode(fs.ModeSymlink | 0o777)
		header.Method = zip.Store
		w, err := zw.CreateHeader(header)
		if err != nil {
			return Entry{}, "", err
		}
		data := []byte(x.link)
		if _, err := w.Write(data); err != nil {
			return Entry{}, "", err
		}
		sum := sha256.Sum256(data)
		entry.Digest, entry.Size = hex.EncodeToString(sum[:]), 0
		return entry, "", nil
	}
	if bare && x.mixed && !x.database {
		data, err := os.ReadFile(from)
		if err != nil {
			return Entry{}, strs.Sentence(err.Error()), nil
		}
		cfg, at := b.placed(Entry{Name: x.name, Kind: x.kind.String(), Title: x.title})
		for _, scrubber := range capable[Scrubber](&b.Registry) {
			// Skip any file if its credentials cannot be scrubbed so a secret-free archive never includes raw secrets.
			if data, err = scrubber.Scrub(cfg, at, data); err != nil {
				return Entry{}, strs.Sentence(err.Error()), nil
			}
		}
		header.SetMode(x.mode)
		w, err := zw.CreateHeader(header)
		if err != nil {
			return Entry{}, "", err
		}
		if _, err := w.Write(data); err != nil {
			return Entry{}, "", err
		}
		sum := sha256.Sum256(data)
		entry.Digest, entry.Size = hex.EncodeToString(sum[:]), int64(len(data))
		return entry, "", nil
	}
	if x.database {
		// A database of a held store was copied while the store was held.
		staged := x.staged
		if staged == "" {
			progress("Copying database "+x.name+"...", -1, -1)
			staged = filepath.Join(staging, strconv.Itoa(len(x.name))+"-"+filepath.Base(x.path))
			if err := sqlitex.Copy(ctx, x.path, staged, copyWait); err != nil {
				if ctx.Err() != nil {
					return Entry{}, "", ctx.Err()
				}
				return Entry{}, strs.Sentence(err.Error()), nil
			}
			defer sqlitex.Remove(staged)
		}
		switch verdict := sqlitex.Check(ctx, staged, true, true, checkLimit); verdict.Valid {
		case sqlitex.Bad:
			log.Warn().Str("database", x.path).Str("reason", verdict.Message).Msg("Database in backup is damaged and was copied as-is")
			progress("Database "+x.name+" is damaged and was copied as-is: "+strs.Sentence(verdict.Message), -1, -1)
		case sqlitex.Unknown:
			log.Warn().Str("database", x.path).Str("reason", verdict.Message).Msg("Database in backup could not be checked and was copied as-is")
			progress("Database "+x.name+" could not be checked and was copied as-is: "+strs.Sentence(verdict.Message), -1, -1)
		}
		from = staged
	}
	in, err := os.Open(from)
	if err != nil {
		return Entry{}, strs.Sentence(err.Error()), nil
	}
	defer in.Close()
	header.SetMode(x.mode)
	w, err := zw.CreateHeader(header)
	if err != nil {
		return Entry{}, "", err
	}
	digest := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, digest), in)
	if err != nil {
		return Entry{}, "", fmt.Errorf("Failed to read %s into archive: %s", x.path, strs.Sentence(err.Error()))
	}
	entry.Size, entry.Digest = n, hexOf(digest)
	return entry, "", nil
}

// hexOf returns the hex-encoded digest from h.
func hexOf(h hash.Hash) string {
	return hex.EncodeToString(h.Sum(nil))
}

// Content summarizes files and byte totals grouped by feature title for a planned backup.
type Content struct {
	// Title is the feature label or installation area name.
	Title string
	Kind  Kind
	Files int
	Bytes int64
}

// Contents previews the grouped file and size breakdown for ask, sorted largest first, along with excluded titles.
func (b *Backup) Contents(ask Ask) ([]Content, []string, error) {
	if err := b.config.FileTooling("Backup"); err != nil {
		return nil, nil, err
	}
	names, err := b.named(ask.Profiles)
	if err != nil {
		return nil, nil, err
	}
	parts, err := b.parts(names, !ask.Alone)
	if err != nil {
		return nil, nil, err
	}
	p := b.plan(parts, archive)
	byTitle := map[string]*Content{}
	var order []string
	for _, m := range p.members {
		if ask.Bare && m.kind == Secret {
			continue
		}
		title := m.title
		if title == "" {
			title = untitled(m.name)
		}
		c := byTitle[title]
		if c == nil {
			c = &Content{Title: title, Kind: m.kind}
			byTitle[title] = c
			order = append(order, title)
		}
		c.Files++
		c.Bytes += m.size
		c.Kind = max(c.Kind, m.kind)
	}
	out := make([]Content, 0, len(order))
	for _, title := range order {
		out = append(out, *byTitle[title])
	}
	slices.SortStableFunc(out, func(a, c Content) int { return cmp.Compare(c.Bytes, a.Bytes) })
	return out, p.left, nil
}

// untitled returns a fallback group label for files without an explicit feature title.
func untitled(name string) string {
	switch {
	case strings.HasPrefix(name, sharedPart+"/"):
		return "Other shared files"
	case strings.HasPrefix(name, profilesPart+"/"):
		profile, _, _ := strings.Cut(strings.TrimPrefix(name, profilesPart+"/"), "/")
		return "Other files in profile " + profile
	}
	return "Files outside settings folder"
}

// Archive describes a backup archive file and its parsed manifest metadata.
type Archive struct {
	Path string
	Size int64
	// Modified is the creation or file modification timestamp.
	Modified time.Time
	// Manifest and Signer are populated when readable; Problem describes read/parse failures.
	Manifest *Manifest
	Signer   Signer
	Problem  string
}

// Name returns the base filename of the archive.
func (a Archive) Name() string {
	return filepath.Base(a.Path)
}

// Reason returns the archive's backup reason from its manifest or filename prefix.
func (a Archive) Reason() string {
	if a.Manifest != nil {
		return a.Manifest.Reason
	}
	return reasonOf(a.Name())
}

// reasonOf infers the backup reason from a filename prefix, or "" if unrecognized.
func reasonOf(name string) string {
	for reason, prefix := range prefixes() {
		if strings.HasPrefix(name, prefix) {
			return reason
		}
	}
	return ""
}

// Archives lists all .zip archives in the configured archive folder, newest first.
func (b *Backup) Archives() ([]Archive, error) {
	entries, err := os.ReadDir(b.Folder())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Archive
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || !strings.EqualFold(filepath.Ext(entry.Name()), ".zip") {
			continue
		}
		out = append(out, b.Look(filepath.Join(b.Folder(), entry.Name())))
	}
	slices.SortFunc(out, func(a, c Archive) int { return c.Modified.Compare(a.Modified) })
	return out, nil
}

// Look inspects a single archive file at path and reads its manifest and signature.
func (b *Backup) Look(path string) Archive {
	a := Archive{Path: path}
	info, err := os.Stat(path)
	if err != nil {
		a.Problem = strs.Sentence(err.Error())
		return a
	}
	a.Size, a.Modified = info.Size(), info.ModTime()
	src, err := openSource(path)
	if err != nil {
		a.Problem = strs.Sentence(err.Error())
		return a
	}
	defer src.close()
	if a.Manifest, a.Signer, err = b.read(src); err != nil {
		a.Problem = strs.Sentence(err.Error())
	} else if !a.Manifest.Made.IsZero() {
		a.Modified = a.Manifest.Made.Local()
	}
	return a
}

// Find resolves a backup archive by path, filename in the archive folder, or 1-based list index.
func (b *Backup) Find(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("Specify an archive path or its number in the archive list.")
	}
	if n, err := strconv.Atoi(name); err == nil && !strings.HasSuffix(name, ".zip") {
		archives, err := b.Archives()
		if err != nil {
			return "", err
		}
		if n < 1 || n > len(archives) {
			return "", fmt.Errorf("Archive #%d not found. The list contains %s.", n, strs.Count(len(archives), "archive"))
		}
		return archives[n-1].Path, nil
	}
	at := fsx.ExpandHome(name)
	if !filepath.IsAbs(at) {
		at = filepath.Join(b.Folder(), at)
		if !strings.EqualFold(filepath.Ext(at), ".zip") && !fsx.Exists(at) {
			at += ".zip"
		}
	}
	if !fsx.Exists(at) {
		return "", fmt.Errorf("Archive not found at %s.", Shown(at))
	}
	return at, nil
}

// Open resolves name as Find does and opens the archive file there for reading, with what Look says of it. It refuses a snapshot folder
// and any file that is not an icebath backup archive, so it never hands out another file of this computer. The caller closes the file.
func (b *Backup) Open(name string) (Archive, *os.File, error) {
	path, err := b.Find(name)
	if err != nil {
		return Archive{}, nil, err
	}
	if !fsx.IsFile(path) {
		return Archive{}, nil, fmt.Errorf("%s is not an archive file. Name an archive from /backup list.", Shown(path))
	}
	a := b.Look(path)
	if a.Manifest == nil {
		return Archive{}, nil, fmt.Errorf("%s is not an icebath backup archive: %s", Shown(path), Shown(strs.Sentence(a.Problem)))
	}
	file, err := os.Open(path)
	if err != nil {
		return Archive{}, nil, fmt.Errorf("Could not open %s: %s", Shown(path), strs.Sentence(err.Error()))
	}
	return a, file, nil
}

// prune removes the oldest archives for reason beyond keep, sparing written, and returns removed paths.
func (b *Backup) prune(reason string, keep int, written string) []string {
	if keep <= 0 {
		return nil
	}
	archives, err := b.Archives()
	if err != nil {
		return nil
	}
	var removed []string
	kept := 0
	for _, a := range archives {
		if reasonOf(a.Name()) != reason {
			continue
		}
		if kept < keep || a.Path == written {
			kept++
			continue
		}
		if err := os.Remove(a.Path); err != nil {
			log.Warn().Str("archive", a.Path).Err(err).Msg("Failed to remove old archive")
			continue
		}
		removed = append(removed, a.Path)
	}
	return removed
}

// Prune removes older archives beyond keep (or each reason's configured retention when keep <= 0).
func (b *Backup) Prune(ctx context.Context, keep int) ([]string, error) {
	var removed []string
	err := b.exclusive(ctx, busyWait, func() error {
		for reason, setting := range map[string]string{ByHand: backupconfig.Keep, BySchedule: backupconfig.ScheduleKeep,
			ByUpdate: backupconfig.UpdateKeep} {
			n := keep
			if n <= 0 {
				n = b.config.GetInt(setting)
			}
			removed = append(removed, b.prune(reason, n, "")...)
		}
		return nil
	})
	return removed, err
}

// Remove deletes an icebath backup archive at path while holding the backup lock.
func (b *Backup) Remove(ctx context.Context, path string) error {
	return b.exclusive(ctx, busyWait, func() error {
		src, err := openSource(path)
		if err != nil {
			return err
		}
		_, _, readErr := b.read(src)
		src.close()
		if readErr != nil {
			return fmt.Errorf("%s is not an icebath backup archive, so it was left untouched.", Shown(path))
		}
		return os.Remove(path)
	})
}
