package icebath

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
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
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	backupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// UploadChunk is the size of the pieces an upload sends an archive in, the size the server streams a download in.
const UploadChunk = 1 << 20

// SaveOptions say where a download goes on this computer and what the program hears while it comes.
type SaveOptions struct {
	// Path is where the person wants the download. A folder that exists, or the folder of a session export, gets each file under the
	// name the server gives it. Any other path names the file of a profile export or a backup archive, with ~ for the home folder and
	// its ending made .tar.gz or .zip. Empty saves in the first default folder of the download that is in no git checkout (Folders)
	Path string
	// Overwrite replaces a file already at the path. Without it a download never replaces a file, and fails before it fetches anything
	// when the file is there
	Overwrite bool
	// Progress is told how far each file came, from the goroutine that downloads it. Nil tells nothing
	Progress func(Transfer)
	// Said receives each line the server says while it makes the files of a session export, with its tone. Nil drops them
	Said func(line string, tone sessionsv1.Tone)
}

// Transfer is how far one file of a download, or one upload, came.
type Transfer struct {
	// File is the base name of the file a download writes, empty for an upload
	File string
	// Path is where that file goes on this computer, empty for an upload
	Path string
	// Bytes are the bytes received or sent so far
	Bytes int64
	// Done is set once the file is complete: checked and in place for a download, stored by the server for an upload
	Done bool
}

// SavedFile is a file a download wrote on this computer, which matches the size and the SHA-256 the server sent for it.
type SavedFile struct {
	// Path is the file's absolute path
	Path string
	// Size is its size in bytes
	Size int64
	// SHA256 is its SHA-256, lowercase hexadecimal
	SHA256 string
}

// UploadedArchive is an archive a server stored for a later call that names it by ID.
type UploadedArchive struct {
	// ID is the upload ID the later call takes: ProfileService Import, Plan and Install, BackupService Verify and Restore
	ID string
	// Size is the size of the stored archive in bytes, equal to what was sent
	Size int64
	// SHA256 is the SHA-256 of the stored archive, lowercase hexadecimal, equal to that of what was sent
	SHA256 string
	// Expires is when the server removes the upload if no call used it
	Expires time.Time
}

// downloadKind is one kind of file a server sends a client: where it goes by default and what a file the person names ends with.
type downloadKind struct {
	// what names the kind in sentences
	what string
	// folder names the default folders: folder in the settings folder, .icebath-folder in the home folder, and icebath-folder-<user ID>
	// in the temporary folder
	folder string
	// settings is set when the settings folder may hold the default folder. A backup archive never goes there: the server of this
	// computer backs that folder up, and would back the archive up inside its own backups
	settings bool
	// endings are what a file of the kind ends with, the first being the ending a file the person names gets. None for a kind that
	// brings files of several kinds
	endings []string
	// many is set for a stream that may bring several files, whose Path is always a folder
	many bool
}

// The kinds of download.
var (
	profileDownload = downloadKind{what: "profile archive", folder: "profile-exports", settings: true, endings: []string{".tar.gz", ".tgz"}}
	backupDownload  = downloadKind{what: "backup archive", folder: "backups", endings: []string{".zip"}}
	sessionDownload = downloadKind{what: "session export", folder: "session-exports", settings: true, many: true}
)

// Kinds of download Folders names the default folders of.
const (
	// DownloadProfile is a profile export (SaveExport)
	DownloadProfile = "profile"
	// DownloadBackup is a backup archive (SaveBackup)
	DownloadBackup = "backup"
	// DownloadSessions is a session export (SaveSessions)
	DownloadSessions = "sessions"
)

// Folders returns the default folders a download of kind (DownloadProfile, DownloadBackup or DownloadSessions) goes to on this
// computer, in the order a download tries them. It takes the first one that is in no git checkout, where a file holding settings or
// transcripts could be committed by mistake: a folder is in a checkout when it, or any folder above it once links are resolved, holds a
// .git entry, and a folder whose path cannot be resolved counts as in one. A profile export and a session export go to a folder of the
// settings folder dir (Home when empty) first, then to one in the home folder, then to one in the temporary folder named with this
// account's user ID. A backup archive skips the settings folder. A download makes the folder it takes readable by this account alone,
// and refuses one that is a link or that another account owns.
func Folders(kind, dir string) ([]string, error) {
	k, err := downloadOf(kind)
	if err != nil {
		return nil, err
	}
	return k.candidates(dir), nil
}

// downloadOf returns the kind of download named kind.
func downloadOf(kind string) (downloadKind, error) {
	switch kind {
	case DownloadProfile:
		return profileDownload, nil
	case DownloadBackup:
		return backupDownload, nil
	case DownloadSessions:
		return sessionDownload, nil
	}
	return downloadKind{}, fmt.Errorf("A download is a %s, a %s or a %s, not %q.", DownloadProfile, DownloadBackup, DownloadSessions, kind)
}

// candidates returns the default folders of k for the settings folder dir, or the one Home returns when dir is empty.
func (k downloadKind) candidates(dir string) []string {
	var out []string
	if k.settings {
		if dir == "" {
			dir, _ = Home()
		}
		if dir != "" {
			out = append(out, filepath.Join(dir, k.folder))
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		out = append(out, filepath.Join(home, ".icebath-"+k.folder))
	}
	return append(out, filepath.Join(os.TempDir(), "icebath-"+k.folder+"-"+strconv.Itoa(os.Getuid())))
}

// SaveExport downloads the archive of profile, the window's profile when empty, to this computer (ProfileService.Export): a .tar.gz
// of the profile's folder without its credentials, installs, tools and cache, with the secrets of its text files masked. The file is
// written beside its final name under a temporary name readable by this account alone, checked against the size and the SHA-256 the
// server sends last, and only then renamed into place, so a download that fails leaves nothing behind, and a file already there is
// replaced only with SaveOptions.Overwrite. A download a move of a client made with Connect cuts off fails with ErrMoved as its cause,
// leaving nothing, and the program downloads again from the server the client reaches now.
func (c *Client) SaveExport(ctx context.Context, profile string, opts SaveOptions) (SavedFile, error) {
	stream, err := profilev1connect.NewProfileServiceClient(c.conn).Export(ctx, &profilev1.ExportRequest{Name: profile})
	if err != nil {
		return SavedFile{}, err
	}
	defer stream.Close()
	saved, err := c.download(profileDownload, opts, func() (piece, error) {
		answer, err := stream.Receive()
		if err != nil {
			return piece{}, err
		}
		return piece{file: answer.GetFileName(), chunk: answer.GetChunk(), size: answer.GetSize(), sha256: answer.GetSha256()}, nil
	})
	if err != nil {
		return SavedFile{}, err
	}
	return saved[0], nil
}

// SaveBackup downloads the backup archive the server's computer holds at archive (BackupService.Download): its path there, its file
// name in the archive folder, or its number in the Archives list. It returns the file and the archive as Archives describes it. The
// archive holds every profile's settings and, unless it was made bare, their keys: it is written as SaveExport writes, readable by this
// account alone, and its default folder is never inside the settings folder.
func (c *Client) SaveBackup(ctx context.Context, archive string, opts SaveOptions) (SavedFile, *backupv1.Archive, error) {
	stream, err := backupv1connect.NewBackupServiceClient(c.conn).Download(ctx, &backupv1.DownloadRequest{Path: archive})
	if err != nil {
		return SavedFile{}, nil, err
	}
	defer stream.Close()
	var described *backupv1.Archive
	saved, err := c.download(backupDownload, opts, func() (piece, error) {
		answer, err := stream.Receive()
		if err != nil {
			return piece{}, err
		}
		if answer.GetArchive() != nil {
			described = answer.GetArchive()
		}
		return piece{file: answer.GetFileName(), chunk: answer.GetChunk(), size: answer.GetSize(), sha256: answer.GetSha256()}, nil
	})
	if err != nil {
		return SavedFile{}, nil, err
	}
	return saved[0], described, nil
}

// errNoFile is what SaveSessions answers a request that makes no file on this computer.
var errNoFile = errors.New("A dry run and an upload to Hugging Face write no file on this computer, so SaveSessions takes neither. Send " +
	"SessionService.Save for them.")

// SaveSessions downloads the files a session export makes (SessionService.Save with its output "-", whatever request says) into a
// folder on this computer: SaveOptions.Path, created when it is missing, or the default folder (Folders). Each file is written as
// SaveExport writes one and checked against the size and the SHA-256 the server sends after its last bytes. It returns every file it
// saved, also when the export failed after some of them, with the export's failure. A dry run and an upload save nothing here and are
// refused: SessionService.Save answers them.
func (c *Client) SaveSessions(ctx context.Context, request *sessionsv1.SaveRequest, opts SaveOptions) ([]SavedFile, error) {
	if request.GetDryRun() || request.GetUpload() {
		return nil, errNoFile
	}
	sent := &sessionsv1.SaveRequest{}
	if request != nil {
		sent = proto.Clone(request).(*sessionsv1.SaveRequest)
	}
	sent.Output = "-"
	stream, err := sessionsv1connect.NewSessionServiceClient(c.conn).Save(ctx, sent)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	return c.download(sessionDownload, opts, func() (piece, error) {
		answer, err := stream.Receive()
		if err != nil {
			return piece{}, err
		}
		return piece{file: answer.GetFile(), chunk: answer.GetData(), size: answer.GetSize(), sha256: answer.GetSha256(),
			line: answer.GetLine(), tone: answer.GetTone(), done: answer.GetDone(), failed: answer.GetFailed()}, nil
	})
}

// piece is one message of a download stream, in the shape every download stream shares.
type piece struct {
	// file is the base name of a file that begins, or of the file chunk belongs to
	file  string
	chunk []byte
	// size and sha256 end the file they follow: its size and its lowercase hexadecimal SHA-256
	size   int64
	sha256 string
	// line is a line the server says while it works, with its tone
	line string
	tone sessionsv1.Tone
	// done ends a stream of several files, and failed says it failed, with line saying why
	done, failed bool
}

// downloading is one download in progress: where its files go, the file it writes now, and the files it finished.
type downloading struct {
	kind downloadKind
	opts SaveOptions
	// folder is where each file goes under the name the server gives it, and named is the file the person named, one of them set
	folder, named string
	now           *partial
	saved         []SavedFile
}

// partial is a file a download writes: its temporary file beside its final path, and what was written to it so far.
type partial struct {
	file, path string
	temp       *os.File
	digest     hash.Hash
	size       int64
}

// download reads the messages of a download stream with receive and saves the files they carry as kind and opts say. It returns the
// files it saved and, when the stream failed, ended before it was complete, or a file could not be saved, why. A file it did not finish
// leaves nothing behind.
func (c *Client) download(kind downloadKind, opts SaveOptions, receive func() (piece, error)) ([]SavedFile, error) {
	d := &downloading{kind: kind, opts: opts}
	if err := d.place(c.dir); err != nil {
		return nil, err
	}
	defer d.drop()
	for {
		p, err := receive()
		switch {
		case errors.Is(err, io.EOF):
			if kind.many || d.now != nil || len(d.saved) == 0 {
				return d.saved, d.cut()
			}
			return d.saved, nil
		case err != nil:
			return d.saved, err
		case p.failed:
			return d.saved, errors.New(strs.Full(cmp.Or(p.line, "The server could not make the "+kind.what+".")))
		}
		if p.line != "" && opts.Said != nil {
			opts.Said(p.line, p.tone)
		}
		if p.file != "" && (d.now == nil || d.now.file != p.file) {
			if err := d.begin(p.file); err != nil {
				return d.saved, err
			}
		}
		if len(p.chunk) > 0 {
			if err := d.write(p.chunk); err != nil {
				return d.saved, err
			}
		}
		if p.sha256 != "" {
			if err := d.finish(p.size, p.sha256); err != nil {
				return d.saved, err
			}
		}
		if p.done {
			if d.now != nil {
				return d.saved, d.cut()
			}
			return d.saved, nil
		}
	}
}

// cut is the error of a download whose stream ended before what it brings was complete.
func (d *downloading) cut() error {
	return fmt.Errorf("The %s stopped before it was complete, so the unfinished file was removed. Download it again.", d.kind.what)
}

// place decides where the download's files go: the path the person named, or the first default folder of the kind for the settings
// folder dir that is in no git checkout, made readable by this account alone.
func (d *downloading) place(dir string) error {
	if d.opts.Path != "" {
		path, err := filepath.Abs(filepath.Clean(fsx.ExpandHome(d.opts.Path)))
		if err != nil {
			return fmt.Errorf("icebath cannot tell where %s is: %w.", d.opts.Path, err)
		}
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			d.folder = path
			return nil
		}
		if d.kind.many {
			d.folder = path
			return made(path)
		}
		d.named = withEnding(path, d.kind.endings)
		return made(filepath.Dir(d.named))
	}
	for _, candidate := range d.kind.candidates(dir) {
		if !inCheckout(candidate) {
			d.folder = candidate
			break
		}
	}
	if d.folder == "" {
		return fmt.Errorf("Every default folder for a %s is inside a git checkout, where the file could be committed by mistake, so "+
			"nothing was downloaded. Name a path outside the checkout.", d.kind.what)
	}
	if err := made(d.folder); err != nil {
		return err
	}
	if info, err := os.Lstat(d.folder); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("The download folder %s is a link, and icebath writes no %s through a link. Remove the link or name another "+
			"path.", d.folder, d.kind.what)
	}
	if owner, ok := profile.OwnerOf(d.folder); ok && owner != os.Getuid() {
		return fmt.Errorf("The download folder %s belongs to another account, so icebath writes no %s there. Remove the folder or name "+
			"another path.", d.folder, d.kind.what)
	}
	return nil
}

// made makes the folder dir, readable by this account alone, when it is missing.
func made(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("Could not make the folder %s, so nothing was downloaded: %w.", dir, err)
	}
	return nil
}

// withEnding returns path with the first of endings as its ending, in place of any of endings it ends with in any letter case, and path
// as it is when endings is empty.
func withEnding(path string, endings []string) string {
	if len(endings) == 0 {
		return path
	}
	for _, ending := range endings {
		if len(path) > len(ending) && strings.EqualFold(path[len(path)-len(ending):], ending) {
			path = path[:len(path)-len(ending)]
			break
		}
	}
	return path + endings[0]
}

// inCheckout reports whether dir is inside a git working tree, and true when its path cannot be resolved.
func inCheckout(dir string) bool {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return true
	}
	for at := fsx.Resolved(abs); ; at = filepath.Dir(at) {
		if fsx.Lexists(filepath.Join(at, ".git")) {
			return true
		}
		if filepath.Dir(at) == at {
			return false
		}
	}
}

// begin starts the file the server named file: it checks the name, refuses a file already at its path without Overwrite, and opens a
// temporary file beside that path, readable by this account alone.
func (d *downloading) begin(file string) error {
	if d.now != nil {
		return fmt.Errorf("The server began %s before it finished %s, so the %s was stopped and the unfinished file removed.", file,
			d.now.file, d.kind.what)
	}
	if !d.kind.many && len(d.saved) > 0 {
		return fmt.Errorf("The server sent %s after the %s it was asked for, so it was not saved.", file, d.kind.what)
	}
	base := filepath.Base(file)
	if base == "." || base == ".." || !filepath.IsLocal(base) {
		return fmt.Errorf("The server named the file of the %s %q, which is no file name, so nothing was saved.", d.kind.what, file)
	}
	path := d.named
	if path == "" {
		path = filepath.Join(d.folder, base)
	}
	if !d.opts.Overwrite && fsx.Lexists(path) {
		return exists(path)
	}
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.part")
	if err != nil {
		return fmt.Errorf("Could not write %s, so nothing was saved: %w.", path, err)
	}
	if err := fsx.Restrict(temp, 0o600); err != nil {
		temp.Close()
		os.Remove(temp.Name())
		return fmt.Errorf("Could not make %s readable by this account alone, so nothing was saved: %w.", path, err)
	}
	d.now = &partial{file: file, path: path, temp: temp, digest: sha256.New()}
	d.told(false)
	return nil
}

// exists is the error of a download that would replace the file at path without being told to.
func exists(path string) error {
	return fmt.Errorf("%s already exists, so the download was not saved over it. Name another path, or allow replacing the file.",
		path)
}

// write appends chunk to the file the download writes.
func (d *downloading) write(chunk []byte) error {
	if d.now == nil {
		return fmt.Errorf("The server sent bytes of the %s before it named their file, so nothing was saved.", d.kind.what)
	}
	if _, err := d.now.temp.Write(chunk); err != nil {
		return fmt.Errorf("Could not write %s, so the unfinished file was removed: %w.", d.now.path, err)
	}
	d.now.digest.Write(chunk)
	d.now.size += int64(len(chunk))
	d.told(false)
	return nil
}

// finish ends the file the download writes: it compares what arrived with size and digest, flushes it to the disk, and renames it into
// place, refusing to replace a file without Overwrite. A file that does not match is removed.
func (d *downloading) finish(size int64, digest string) error {
	now := d.now
	if now == nil {
		return fmt.Errorf("The server ended a file of the %s it never began, so nothing was saved.", d.kind.what)
	}
	got := hex.EncodeToString(now.digest.Sum(nil))
	if size != now.size || !strings.EqualFold(digest, got) {
		return fmt.Errorf("%s arrived as %s with the SHA-256 %s, and the server sent %s with the SHA-256 %s, so it was removed. Download "+
			"it again.", now.file, strs.Count(int(now.size), "byte"), got, strs.Count(int(size), "byte"), strings.ToLower(digest))
	}
	err := now.temp.Sync()
	if closed := now.temp.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return fmt.Errorf("Could not write %s, so the unfinished file was removed: %w.", now.path, err)
	}
	if d.opts.Overwrite {
		err = fsx.Retry(func() error { return os.Rename(now.temp.Name(), now.path) })
	} else {
		err = fsx.RenameFresh(now.temp.Name(), now.path)
	}
	switch {
	case errors.Is(err, fs.ErrExist):
		return exists(now.path)
	case err != nil:
		return fmt.Errorf("Could not put %s in place, so the unfinished file was removed: %w.", now.path, err)
	}
	settle(filepath.Dir(now.path))
	d.now = nil
	d.saved = append(d.saved, SavedFile{Path: now.path, Size: now.size, SHA256: got})
	if d.opts.Progress != nil {
		d.opts.Progress(Transfer{File: now.file, Path: now.path, Bytes: now.size, Done: true})
	}
	return nil
}

// settle asks the system to write the entry of a file renamed into dir to the disk, where it can: a folder cannot be flushed on
// Windows, which keeps the entry safe on its own.
func settle(dir string) {
	if folder, err := os.Open(dir); err == nil {
		folder.Sync()
		folder.Close()
	}
}

// told tells Progress how far the file the download writes came.
func (d *downloading) told(done bool) {
	if d.opts.Progress != nil && d.now != nil {
		d.opts.Progress(Transfer{File: d.now.file, Path: d.now.path, Bytes: d.now.size, Done: done})
	}
}

// drop removes the temporary file of a file the download did not finish.
func (d *downloading) drop() {
	if d.now != nil {
		d.now.temp.Close()
		os.Remove(d.now.temp.Name())
		d.now = nil
	}
}

// UploadProfile sends archive, a .tar.gz profile archive or distribution this program holds, to the server (ProfileService.Upload), in
// pieces of UploadChunk bytes, and returns the upload, whose size and SHA-256 it checked against what it sent. ImportRequest.upload,
// PlanRequest.upload and InstallRequest.upload name it, and the server removes it after an hour when no Import or Install used it.
// progress, nil for none, is told how many bytes went. A reading of archive that fails ends the upload, and the server keeps nothing.
func (c *Client) UploadProfile(ctx context.Context, archive io.Reader, progress func(Transfer)) (UploadedArchive, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := profilev1connect.NewProfileServiceClient(c.conn).Upload(ctx)
	if err != nil {
		return UploadedArchive{}, err
	}
	sent, digest, err := sendArchive(archive, progress, func(chunk []byte) error {
		return stream.Send(&profilev1.UploadRequest{Chunk: chunk})
	})
	if err != nil {
		return UploadedArchive{}, err
	}
	answer, err := stream.CloseAndReceive()
	if err != nil {
		return UploadedArchive{}, err
	}
	return stored(UploadedArchive{ID: answer.GetUpload(), Size: answer.GetSize(), SHA256: answer.GetSha256(),
		Expires: time.Unix(answer.GetExpires(), 0)}, sent, digest, progress)
}

// UploadBackup sends archive, a backup archive this program holds, to the server (BackupService.Upload), as UploadProfile sends one,
// and returns the upload with the archive as Archives describes it. VerifyRequest.upload and RestoreRequest.upload name it. The server
// refuses a file that is no icebath backup archive and keeps nothing of it.
func (c *Client) UploadBackup(ctx context.Context, archive io.Reader, progress func(Transfer)) (UploadedArchive, *backupv1.Archive,
	error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := backupv1connect.NewBackupServiceClient(c.conn).Upload(ctx)
	if err != nil {
		return UploadedArchive{}, nil, err
	}
	sent, digest, err := sendArchive(archive, progress, func(chunk []byte) error {
		return stream.Send(&backupv1.UploadRequest{Chunk: chunk})
	})
	if err != nil {
		return UploadedArchive{}, nil, err
	}
	answer, err := stream.CloseAndReceive()
	if err != nil {
		return UploadedArchive{}, nil, err
	}
	uploaded, err := stored(UploadedArchive{ID: answer.GetUpload(), Size: answer.GetSize(), SHA256: answer.GetSha256(),
		Expires: time.Unix(answer.GetExpires(), 0)}, sent, digest, progress)
	if err != nil {
		return UploadedArchive{}, nil, err
	}
	return uploaded, answer.GetArchive(), nil
}

// UploadSessions sends exported, a JSONL session export this program holds (SaveSessions saves one with the format jsonl), to the server
// (SessionService.Upload), as UploadProfile sends an archive, and returns the upload, whose size and SHA-256 it checked against what it
// sent. RestoreRequest.upload names it, so RestoreSessions restores the export's sessions on a server on any computer. The server removes
// the upload once a restore of it ended without a failure, and after an hour when none did.
func (c *Client) UploadSessions(ctx context.Context, exported io.Reader, progress func(Transfer)) (UploadedArchive, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := sessionsv1connect.NewSessionServiceClient(c.conn).Upload(ctx)
	if err != nil {
		return UploadedArchive{}, err
	}
	sent, digest, err := sendArchive(exported, progress, func(chunk []byte) error {
		return stream.Send(&sessionsv1.UploadRequest{Chunk: chunk})
	})
	if err != nil {
		return UploadedArchive{}, err
	}
	answer, err := stream.CloseAndReceive()
	if err != nil {
		return UploadedArchive{}, err
	}
	return stored(UploadedArchive{ID: answer.GetUpload(), Size: answer.GetSize(), SHA256: answer.GetSha256(),
		Expires: time.Unix(answer.GetExpires(), 0)}, sent, digest, progress)
}

// UploadDistribution packs the profile distribution in folder, a folder on this computer, as PackDistribution packs it and sends it to
// the server as UploadProfile sends an archive, packing while it sends. PlanRequest.upload and InstallRequest.upload name the upload.
func (c *Client) UploadDistribution(ctx context.Context, folder string, progress func(Transfer)) (UploadedArchive, error) {
	reader, writer := io.Pipe()
	packed := make(chan error, 1)
	go func() {
		err := PackDistribution(writer, folder)
		writer.CloseWithError(err)
		packed <- err
	}()
	uploaded, err := c.UploadProfile(ctx, reader, progress)
	// A packing still running ends at its next write, so it never outlives the upload.
	reader.Close()
	if failed := <-packed; failed != nil && !errors.Is(failed, io.ErrClosedPipe) {
		return UploadedArchive{}, failed
	}
	return uploaded, err
}

// sendArchive reads archive in pieces of UploadChunk bytes and sends each with send, telling progress how many bytes went. It returns
// how many bytes it sent and their SHA-256, and fails when reading archive fails or the stream broke. A stream the server answered
// early, which a send reads as its end, stops the sending, and the answer says why.
func sendArchive(archive io.Reader, progress func(Transfer), send func([]byte) error) (int64, string, error) {
	digest := sha256.New()
	var sent int64
	for {
		chunk := make([]byte, UploadChunk)
		n, err := readChunk(archive, chunk)
		if n > 0 {
			if failed := send(chunk[:n]); failed != nil {
				if errors.Is(failed, io.EOF) {
					return sent, hex.EncodeToString(digest.Sum(nil)), nil
				}
				return sent, "", failed
			}
			digest.Write(chunk[:n])
			sent += int64(n)
			if progress != nil {
				progress(Transfer{Bytes: sent})
			}
		}
		switch {
		case errors.Is(err, io.EOF):
			return sent, hex.EncodeToString(digest.Sum(nil)), nil
		case err != nil:
			return sent, "", fmt.Errorf("The archive could not be read, so the upload was stopped and the server keeps nothing of it: %w",
				err)
		}
	}
}

// readChunk reads from r until buf is full, r ends (io.EOF) or reading fails, and returns how many bytes it read.
func readChunk(r io.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		read, err := r.Read(buf[n:])
		n += read
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// stored returns uploaded once its size and SHA-256 match the sent bytes and their SHA-256, and tells progress the upload is done.
func stored(uploaded UploadedArchive, sent int64, digest string, progress func(Transfer)) (UploadedArchive, error) {
	if uploaded.Size != sent || !strings.EqualFold(uploaded.SHA256, digest) {
		return UploadedArchive{}, fmt.Errorf("The server stored %s with the SHA-256 %s, and this client sent %s with the SHA-256 %s, so "+
			"the upload is not the archive that was sent. Send it again.", strs.Count(int(uploaded.Size), "byte"), uploaded.SHA256,
			strs.Count(int(sent), "byte"), digest)
	}
	if progress != nil {
		progress(Transfer{Bytes: sent, Done: true})
	}
	return uploaded, nil
}

// PackDistribution writes the profile distribution in folder, a folder on this computer, to w as the .tar.gz archive a server takes
// as an uploaded distribution: every file and folder below folder at the archive's root, by its path relative to folder with forward
// slashes, with its permission bits and modification time and no owner. A .git entry at the root is left out, as the server leaves it
// out of a distribution it clones. A link anywhere below folder, a junction on Windows included, and any file that is neither a regular
// file nor a folder are refused, since a distribution holds files and folders alone. folder may start with ~ for the home folder.
func PackDistribution(w io.Writer, folder string) error {
	abs, err := filepath.Abs(fsx.ExpandHome(folder))
	if err != nil {
		return fmt.Errorf("icebath cannot tell where %s is: %w.", folder, err)
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return fmt.Errorf("%s is no folder on this computer, so there is no distribution to send.", folder)
	}
	// The folder the person named may be reached through a link, which the walk would not enter. Links below it are refused.
	root := fsx.Resolved(abs)
	zipped := gzip.NewWriter(w)
	archive := tar.NewWriter(zipped)
	err = filepath.WalkDir(root, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("Could not read %s, so the distribution was not packed: %w.", at, err)
		}
		if at == root {
			return nil
		}
		rel, err := filepath.Rel(root, at)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if name == ".git" {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		kind := entry.Type()
		if kind&fs.ModeSymlink != 0 || kind&fs.ModeIrregular != 0 {
			return fmt.Errorf("%s is a link, and a distribution holds only files and folders, so it was not packed. Replace the link with "+
				"what it leads to.", at)
		}
		if !entry.IsDir() && !kind.IsRegular() {
			return fmt.Errorf("%s is neither a file nor a folder, and a distribution holds only files and folders, so it was not packed.",
				at)
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("Could not read %s, so the distribution was not packed: %w.", at, err)
		}
		if entry.IsDir() {
			return archive.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: int64(info.Mode().Perm()),
				ModTime: info.ModTime()})
		}
		return packFile(archive, at, name, info)
	})
	if err == nil {
		err = archive.Close()
	}
	if err == nil {
		err = zipped.Close()
	}
	return err
}

// packFile writes the regular file at path to archive under name, exactly as many bytes as info says it holds.
func packFile(archive *tar.Writer, path, name string, info fs.FileInfo) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("Could not read %s, so the distribution was not packed: %w.", path, err)
	}
	defer file.Close()
	if err := archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: info.Size(), Mode: int64(info.Mode().Perm()),
		ModTime: info.ModTime()}); err != nil {
		return err
	}
	if _, err := io.CopyN(archive, file, info.Size()); err != nil {
		return fmt.Errorf("%s changed while it was packed, so the distribution was not packed: %w.", path, err)
	}
	return nil
}
