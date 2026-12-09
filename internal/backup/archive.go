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
	"os"
	"path/filepath"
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

// Why a backup was taken, which its manifest names and the name of an archive starts with
const (
	ByHand     = "hand"
	BySchedule = "schedule"
	ByUpdate   = "update"
	ByRestore  = "restore"
)

// How the name of an archive starts, by why it was taken
var prefixes = map[string]string{ByHand: "icebath-backup-", BySchedule: "scheduled-", ByUpdate: "pre-update-"}

// How long a copy of a database waits for its writers
const copyWait = 10 * time.Second

// What a backup is asked to hold, and where it goes
type Ask struct {
	// Profiles whose folders it holds, every profile when none
	Profiles []string
	// What every profile shares is left out, for a backup of one profile to bring into another installation
	Alone bool
	// Keys and passwords are left out whatever the settings say
	Bare bool
	// File or folder it is written to, the folder of archives when empty
	Output string
}

// What a backup or a restore tells as it goes: a line a user reads, empty while it only moves on, and how far it got of the files,
// both negative for a line that leaves the count as it was
type Progress func(line string, done, total int)

// Says nothing
func quiet(string, int, int) {}

// An archive written
type Made struct {
	Path     string
	Manifest *Manifest
	// Bytes of the archive
	Size int64
	// Archives removed past the number kept
	Pruned []string
}

// Holds less than was asked: files that could not be taken, which the manifest lists with why
func (m Made) Incomplete() bool {
	return len(m.Manifest.Failed) > 0
}

// Takes a full backup into one signed archive, for a user who asked
func (b *Backup) Create(ctx context.Context, ask Ask, progress Progress) (Made, error) {
	// Asked before the lock as well as in create, so a refused backup never waits behind another one or reads as ErrBusy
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

// Writes the archive of the ask for the reason, the lock of backups held, then removes the oldest of the reason past those kept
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
	progress("Looking through what to back up...", 0, 0)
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
	if err := b.write(ctx, out, m, p.members, progress); err != nil {
		return Made{}, err
	}
	made := Made{Path: out, Manifest: m}
	if info, err := os.Stat(out); err == nil {
		made.Size = info.Size()
	}
	keep := map[string]string{ByHand: backupconfig.Keep, BySchedule: backupconfig.ScheduleKeep, ByUpdate: backupconfig.UpdateKeep}[reason]
	// Older archives go only once this one holds all it was asked to, and only from the folder of archives
	if keep != "" && !made.Incomplete() && filepath.Dir(out) == b.Folder() {
		made.Pruned = b.prune(reason, b.config.GetInt(keep), out)
	}
	log.Info().Str("archive", out).Int("files", len(m.Members)).Int64("bytes", made.Size).Int("failed", len(m.Failed)).
		Str("reason", reason).Msg("Took a backup")
	return made, nil
}

// File an archive is written to: the one asked for, a .zip ending added, in the folder asked for under the name of the reason, otherwise in
// the folder of archives
func (b *Backup) output(asked, reason string) (string, error) {
	name := prefixes[cmp.Or(reason, ByHand)] + time.Now().UTC().Format(stamp) + ".zip"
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
		return "", fmt.Errorf("The folder %s can't be made: %s", filepath.Dir(out), strs.Sentence(err.Error()))
	}
	// A name taken a moment ago gets a number
	base := strings.TrimSuffix(out, ".zip")
	for i := 2; fsx.Lexists(out); i++ {
		out = base + "-" + strconv.Itoa(i) + ".zip"
	}
	return out, nil
}

// How the time a backup was taken is written in its name, UTC, so names sort as times do
const stamp = "20060102-150405"

// Writes the members and the signed manifest into an archive at out, through a file beside it that takes its place once whole, for its
// owner alone. A member that can't be read is left out and named in the manifest. Anything else that fails fails the archive
func (b *Backup) write(ctx context.Context, out string, m *Manifest, members []member, progress Progress) (err error) {
	dir, mine := filepath.Dir(out), ".icebath-backup-"+strconv.Itoa(os.Getpid())+"-"
	sweepLeft(dir, archiveName, stageName)
	partial := filepath.Join(dir, mine+filepath.Base(out)+".partial")
	file, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("The archive can't be written to %s: %s", dir, strs.Sentence(err.Error()))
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
	total := len(members)
	for i, x := range members {
		if err := ctx.Err(); err != nil {
			return err
		}
		progress("", i, total)
		entry, problem, err := b.add(ctx, zw, x, staging, !m.Secrets, progress)
		if err != nil {
			return err
		}
		if problem != "" {
			m.Failed = append(m.Failed, x.name+": "+problem)
			progress("Left out "+x.name+": "+problem, i+1, total)
			continue
		}
		m.Members = append(m.Members, entry)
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

// Adds one member to the archive: a link as its text, a database through a copy SQLite takes of it, a file that holds credentials among
// other things without them for an archive that holds no keys, any other file as it is. Why it was left out when it could not be read; an
// error only for what fails the archive
func (b *Backup) add(ctx context.Context, zw *zip.Writer, x member, staging string, bare bool, progress Progress) (Entry, string, error) {
	entry := Entry{Name: x.name, Mode: uint32(x.mode), Kind: x.kind.String(), Database: x.database, Title: x.title, Mixed: x.mixed,
		Link: x.link}
	header := &zip.FileHeader{Name: x.name, Method: zip.Deflate}
	if info, err := os.Lstat(x.path); err == nil {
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
		data, err := os.ReadFile(x.path)
		if err != nil {
			return Entry{}, strs.Sentence(err.Error()), nil
		}
		cfg, at := b.placed(Entry{Name: x.name, Kind: x.kind.String(), Title: x.title})
		for _, scrubber := range capable[Scrubber](&b.Registry) {
			data = scrubber.Scrub(cfg, at, data)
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
	from := x.path
	if x.database {
		progress("Copying the database "+x.name+"...", -1, -1)
		staged := filepath.Join(staging, strconv.Itoa(len(x.name))+"-"+filepath.Base(x.path))
		if err := sqlitex.Copy(ctx, x.path, staged, copyWait); err != nil {
			if ctx.Err() != nil {
				return Entry{}, "", ctx.Err()
			}
			return Entry{}, strs.Sentence(err.Error()), nil
		}
		defer sqlitex.Remove(staged)
		switch verdict := sqlitex.Check(ctx, staged, true, true, checkLimit); verdict.Valid {
		case sqlitex.Bad:
			log.Warn().Str("database", x.path).Str("reason", verdict.Message).Msg("A database in the backup is damaged and was copied unchanged")
			progress("The database "+x.name+" is damaged and was copied unchanged: "+strs.Sentence(verdict.Message), -1, -1)
		case sqlitex.Unknown:
			log.Warn().Str("database", x.path).Str("reason", verdict.Message).Msg("A database in the backup could not be checked and was copied unchanged")
			progress("The database "+x.name+" could not be checked at the moment and was copied unchanged: "+strs.Sentence(verdict.Message), -1, -1)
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
		return Entry{}, "", fmt.Errorf("%s could not be fully read into the archive: %s", x.path, strs.Sentence(err.Error()))
	}
	entry.Size, entry.Digest = n, hexOf(digest)
	return entry, "", nil
}

// Sum of the hash in hex
func hexOf(h hash.Hash) string {
	return hex.EncodeToString(h.Sum(nil))
}

// What a full backup holds of one thing the features keep
type Content struct {
	// What the features call it, or the part of the installation it is in
	Title string
	Kind  Kind
	Files int
	Bytes int64
}

// What a full backup of the ask would hold now, largest first, and the titles the settings leave out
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

// What a file no feature named is listed as, by the part it is in
func untitled(name string) string {
	switch {
	case strings.HasPrefix(name, sharedPart+"/"):
		return "Other shared files"
	case strings.HasPrefix(name, profilesPart+"/"):
		profile, _, _ := strings.Cut(strings.TrimPrefix(name, profilesPart+"/"), "/")
		return "Other files in the " + profile + " profile"
	}
	return "Files outside the settings folder"
}

// An archive in the folder of archives as a list shows it
type Archive struct {
	Path string
	Size int64
	// When the file was written, which is when it was taken
	Modified time.Time
	// What it holds and who signed it, nil with the reason it does not read
	Manifest *Manifest
	Signer   Signer
	Problem  string
}

// Name of the archive's file
func (a Archive) Name() string {
	return filepath.Base(a.Path)
}

// Why the archive was taken, by its manifest or by its name
func (a Archive) Reason() string {
	if a.Manifest != nil {
		return a.Manifest.Reason
	}
	return reasonOf(a.Name())
}

// Why an archive of the name was taken, by how its name starts. Empty for an archive no backup of icebath named
func reasonOf(name string) string {
	for reason, prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			return reason
		}
	}
	return ""
}

// Every archive in the folder of archives, the newest first, each with its manifest read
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

// The archive at the path as a list shows it, read wherever it lies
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

// The archive a user names: a path, or the name of one in the folder of archives, or its place in the list from one
func (b *Backup) Find(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("Give the archive's file or its number in the archive list.")
	}
	if n, err := strconv.Atoi(name); err == nil && !strings.HasSuffix(name, ".zip") {
		archives, err := b.Archives()
		if err != nil {
			return "", err
		}
		if n < 1 || n > len(archives) {
			return "", fmt.Errorf("There is no archive number %d. The list has %s.", n, strs.Count(len(archives), "archive"))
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
		return "", fmt.Errorf("There is no archive at %s.", at)
	}
	return at, nil
}

// Removes the oldest archives of the reason past those kept, never the one just written: what it removed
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
			log.Warn().Str("archive", a.Path).Err(err).Msg("An old archive could not be removed")
			continue
		}
		removed = append(removed, a.Path)
	}
	return removed
}

// Removes the oldest archives icebath made past keep of each reason, now: those of the schedule and of updates by their own settings
// when keep is zero. What it removed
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

// Removes the archive at the path, one of the folder of archives or any the user names
func (b *Backup) Remove(ctx context.Context, path string) error {
	return b.exclusive(ctx, busyWait, func() error {
		src, err := openSource(path)
		if err != nil {
			return err
		}
		_, _, readErr := b.read(src)
		src.close()
		if readErr != nil {
			return fmt.Errorf("%s is not an icebath backup, so it was left in place.", path)
		}
		return os.Remove(path)
	})
}
