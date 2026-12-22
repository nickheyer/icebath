package icebath

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	backupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// digestOf returns the SHA-256 of the file at path, lowercase hexadecimal.
func digestOf(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// entries returns the names in the folder dir, which a download must leave holding its finished files alone.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	listed, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range listed {
		names = append(names, entry.Name())
	}
	return names
}

// private reports, where file modes say it, whether the file at path is readable by this account alone.
func private(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != mode {
		t.Errorf("%s has the mode %v, want %v", path, info.Mode().Perm(), mode)
	}
}

// TestFilesCrossBetweenThisComputerAndTheServer verifies, against a server in this process, that a profile export, a session export
// and a backup archive are saved on this computer whole, checked against the digest the server sends, readable by this account alone,
// in the folder the person names or the default one, never over a file already there unless told, and with nothing else left behind;
// and that an archive this computer holds goes up and is used by the call that names it.
func TestFilesCrossBetweenThisComputerAndTheServer(t *testing.T) {
	j := begin(t, ClientOptions{})
	ctx, c := j.ctx, j.c

	t.Run("AProfileExport", func(t *testing.T) {
		folder := t.TempDir()
		var heard []Transfer
		saved, err := c.SaveExport(ctx, "", SaveOptions{Path: folder, Progress: func(p Transfer) { heard = append(heard, p) }})
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(saved.Path) != folder || !strings.HasSuffix(saved.Path, ".tar.gz") || digestOf(t, saved.Path) != saved.SHA256 {
			t.Errorf("SaveExport() saved %+v, want a .tar.gz in %s with the digest the server sent", saved, folder)
		}
		if info, err := os.Stat(saved.Path); err != nil || info.Size() != saved.Size {
			t.Errorf("the saved export is %v (%v), want %d bytes", info, err, saved.Size)
		}
		private(t, saved.Path, 0o600)
		if len(heard) == 0 || !heard[len(heard)-1].Done || heard[len(heard)-1].Bytes != saved.Size {
			t.Errorf("Progress heard %+v, want the bytes and then the end", heard)
		}
		if names := entries(t, folder); !slices.Equal(names, []string{filepath.Base(saved.Path)}) {
			t.Errorf("the folder holds %q, want the export alone", names)
		}

		named := filepath.Join(folder, "mine.tgz")
		first, err := c.SaveExport(ctx, "", SaveOptions{Path: named})
		if err != nil {
			t.Fatal(err)
		}
		if first.Path != filepath.Join(folder, "mine.tar.gz") {
			t.Errorf("SaveExport(%s) saved %s, want mine.tar.gz beside it", named, first.Path)
		}
		if _, err := c.SaveExport(ctx, "", SaveOptions{Path: named}); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Errorf("SaveExport() over a file already there = %v, want a refusal", err)
		}
		if digestOf(t, first.Path) != first.SHA256 || len(entries(t, folder)) != 2 {
			t.Errorf("a refused save changed the file or left %q", entries(t, folder))
		}
		again, err := c.SaveExport(ctx, "", SaveOptions{Path: named, Overwrite: true})
		if err != nil || again.Path != first.Path || digestOf(t, again.Path) != again.SHA256 || len(entries(t, folder)) != 2 {
			t.Errorf("SaveExport() told to overwrite = (%+v, %v), leaving %q", again, err, entries(t, folder))
		}

		archive, err := os.Open(again.Path)
		if err != nil {
			t.Fatal(err)
		}
		defer archive.Close()
		var sent []Transfer
		uploaded, err := c.UploadProfile(ctx, archive, func(p Transfer) { sent = append(sent, p) })
		if err != nil {
			t.Fatal(err)
		}
		if uploaded.ID == "" || uploaded.Size != again.Size || uploaded.SHA256 != again.SHA256 || !uploaded.Expires.After(time.Now()) {
			t.Errorf("UploadProfile() = %+v, want the archive stored", uploaded)
		}
		if len(sent) == 0 || !sent[len(sent)-1].Done || sent[len(sent)-1].Bytes != again.Size {
			t.Errorf("the upload's progress = %+v, want the bytes and then the end", sent)
		}
		imported, err := profilev1connect.NewProfileServiceClient(c.Conn()).Import(ctx, &profilev1.ImportRequest{Upload: uploaded.ID,
			Name: "restored"})
		if err != nil || imported.GetName() != "restored" {
			t.Errorf("Import() of the upload = (%v, %v), want the profile restored", imported, err)
		}
	})

	t.Run("TheDefaultFolder", func(t *testing.T) {
		folders, err := Folders(DownloadProfile, j.srv.Dir())
		if err != nil || len(folders) != 3 || folders[0] != filepath.Join(j.srv.Dir(), "profile-exports") {
			t.Fatalf("Folders(profile) = (%q, %v), want the settings folder's first", folders, err)
		}
		saved, err := c.SaveExport(ctx, "", SaveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(saved.Path) != folders[0] || digestOf(t, saved.Path) != saved.SHA256 {
			t.Errorf("SaveExport() with no path saved %s, want it in %s", saved.Path, folders[0])
		}
		private(t, folders[0], 0o700)
		backups, err := Folders(DownloadBackup, j.srv.Dir())
		if err != nil || slices.ContainsFunc(backups, func(folder string) bool { return strings.HasPrefix(folder, j.srv.Dir()) }) {
			t.Errorf("Folders(backup) = (%q, %v), want none in the settings folder", backups, err)
		}
		if _, err := Folders("pictures", j.srv.Dir()); err == nil {
			t.Error("Folders() of an unknown kind succeeded")
		}
	})

	t.Run("ASessionExport", func(t *testing.T) {
		session, _ := opened(t, ctx, c, "")
		w := watch(t, ctx, c, session)
		say(t, ctx, c, session, sayHello)
		w.turn(t, "the greeting", nil)
		folder := filepath.Join(t.TempDir(), "exports")
		var said []string
		files, err := c.SaveSessions(ctx, &sessionsv1.SaveRequest{Format: "jsonl", Session: session}, SaveOptions{Path: folder,
			Said: func(line string, _ sessionsv1.Tone) { said = append(said, line) }})
		if err != nil {
			t.Fatalf("SaveSessions() = %v (the server said %q)", err, said)
		}
		if len(files) != 1 || filepath.Dir(files[0].Path) != folder || digestOf(t, files[0].Path) != files[0].SHA256 {
			t.Fatalf("SaveSessions() saved %+v, want the session's file in %s", files, folder)
		}
		if data, _ := os.ReadFile(files[0].Path); !strings.Contains(string(data), sayHello) {
			t.Errorf("the session export holds %q, want the session's messages", data)
		}
		private(t, files[0].Path, 0o600)
		if _, err := c.SaveSessions(ctx, &sessionsv1.SaveRequest{Format: "jsonl", Session: session}, SaveOptions{Path: folder}); err == nil {
			t.Error("SaveSessions() over a file already there succeeded")
		}
		if names := entries(t, folder); len(names) != 1 {
			t.Errorf("the export folder holds %q, want the one file", names)
		}
		if _, err := c.SaveSessions(ctx, &sessionsv1.SaveRequest{DryRun: true}, SaveOptions{Path: folder}); !errors.Is(err, errNoFile) {
			t.Errorf("SaveSessions() of a dry run = %v, want it refused", err)
		}
	})

	t.Run("ABackup", func(t *testing.T) {
		backups := backupv1connect.NewBackupServiceClient(c.Conn())
		creating, err := backups.Create(ctx, &backupv1.CreateRequest{Bare: true})
		created := finished(t, creating, err).GetArchive()
		folder := t.TempDir()
		saved, described, err := c.SaveBackup(ctx, created.GetPath(), SaveOptions{Path: filepath.Join(folder, "copy")})
		if err != nil {
			t.Fatal(err)
		}
		if saved.Path != filepath.Join(folder, "copy.zip") || digestOf(t, saved.Path) != saved.SHA256 ||
			described.GetPath() != created.GetPath() {
			t.Errorf("SaveBackup() = (%+v, %v), want copy.zip, described as it was created", saved, described)
		}
		private(t, saved.Path, 0o600)
		archive, err := os.Open(saved.Path)
		if err != nil {
			t.Fatal(err)
		}
		defer archive.Close()
		uploaded, read, err := c.UploadBackup(ctx, archive, nil)
		if err != nil || uploaded.SHA256 != saved.SHA256 || read == nil {
			t.Fatalf("UploadBackup() = (%+v, %v, %v), want the archive stored and described", uploaded, read, err)
		}
		verifying, err := backups.Verify(ctx, &backupv1.VerifyRequest{Upload: uploaded.ID})
		finished(t, verifying, err)
	})
}

// backupTask is the event stream of a BackupService task, such as Create or Verify.
type backupTask interface {
	Receive() (*backupv1.Event, error)
	Close() error
}

// finished reads the events of a backup task that opened as stream, or failed to open with err, and returns its result, failing the test
// when the task ends without one or found problems.
func finished(t *testing.T, stream backupTask, err error) *backupv1.Done {
	t.Helper()
	defer step(t, "a backup task")()
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	for {
		event, err := stream.Receive()
		if err != nil {
			t.Fatalf("the backup task ended before its result: %v", err)
		}
		if done := event.GetDone(); done != nil {
			if len(done.GetProblems()) > 0 {
				t.Errorf("the backup task found %q", done.GetProblems())
			}
			return done
		}
	}
}

// cutting is a profile service on another computer that answers List as listing does and each export by the profile it names: "cut"
// fails after the first bytes, "short" ends after them without its last message, "wrong" ends with a SHA-256 the bytes do not have,
// "unnamed" names its file "..", and any other name sends a whole file. Its uploads answer a SHA-256 the bytes do not have.
type cutting struct {
	listing
}

func (c cutting) Mount(services *connect.Server) {
	profilev1connect.RegisterProfileServiceHandler(services, c)
}

// cutBytes are the bytes every export of cutting sends.
const cutBytes = "a sample archive"

func (cutting) Export(_ context.Context, request *profilev1.ExportRequest, stream profilev1connect.ProfileServiceExportServerStream) error {
	file := "sample.tar.gz"
	if request.GetName() == "unnamed" {
		file = ".."
	}
	if err := stream.Send(&profilev1.ExportResponse{Name: request.GetName(), FileName: file}); err != nil {
		return err
	}
	if err := stream.Send(&profilev1.ExportResponse{Chunk: []byte(cutBytes)}); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(cutBytes))
	switch request.GetName() {
	case "cut":
		return connect.NewError(connect.CodeUnavailable, "The export stopped in the middle.")
	case "short":
		return nil
	case "wrong":
		sum[0] ^= 0xff
	}
	return stream.Send(&profilev1.ExportResponse{Size: int64(len(cutBytes)), Sha256: hex.EncodeToString(sum[:])})
}

func (cutting) Upload(_ context.Context, stream profilev1connect.ProfileServiceUploadServerStream) (*profilev1.UploadResponse, error) {
	var size int64
	for {
		part, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		size += int64(len(part.GetChunk()))
	}
	return &profilev1.UploadResponse{Upload: "sample", Size: size, Sha256: strings.Repeat("0", 64),
		Expires: time.Now().Add(time.Hour).Unix()}, nil
}

// failingReader gives its bytes and then fails.
type failingReader struct {
	given bool
}

func (f *failingReader) Read(p []byte) (int, error) {
	if !f.given {
		f.given = true
		return copy(p, "the start"), nil
	}
	return 0, errors.New("the disk went away")
}

// TestADownloadThatFailsLeavesNothing verifies, against a server on another computer, that a download cut in the middle, one that
// ends before its last message, one whose bytes do not match the digest and one with no file name each fail and leave nothing in the
// folder, that a whole one is saved, and that an upload the server stored otherwise than it was sent, or whose reading fails, fails.
func TestADownloadThatFailsLeavesNothing(t *testing.T) {
	isolated(t)
	far := remoteServing(t, "secret-password-31", cutting{listing{names: []string{"default"}}})
	ctx := timed(t)
	c, err := Remote(ctx, far.link(t), ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, name := range []string{"cut", "short", "wrong", "unnamed"} {
		folder := t.TempDir()
		if _, err := c.SaveExport(ctx, name, SaveOptions{Path: folder}); err == nil {
			t.Errorf("SaveExport() of the %s export succeeded", name)
		}
		if names := entries(t, folder); len(names) != 0 {
			t.Errorf("the %s export left %q", name, names)
		}
	}
	if _, err := c.SaveExport(ctx, "cut", SaveOptions{Path: t.TempDir()}); func() bool {
		refusal, ok := RefusalOf(err)
		return !ok || refusal.Code != connect.CodeUnavailable
	}() {
		t.Errorf("the cut export failed with %v, want the server's error", err)
	}
	folder := t.TempDir()
	saved, err := c.SaveExport(ctx, "whole", SaveOptions{Path: folder})
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(saved.Path); string(data) != cutBytes || filepath.Base(saved.Path) != "sample.tar.gz" {
		t.Errorf("the whole export saved %q at %s", data, saved.Path)
	}
	if _, err := c.UploadProfile(ctx, strings.NewReader(cutBytes), nil); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("UploadProfile() stored otherwise than sent = %v, want it refused", err)
	}
	if _, err := c.UploadProfile(ctx, &failingReader{}, nil); err == nil || !strings.Contains(err.Error(), "the disk went away") {
		t.Errorf("UploadProfile() of an archive whose reading fails = %v, want that failure", err)
	}
}

// TestADistributionIsPackedFromItsFolder verifies that PackDistribution packs the files and folders of a distribution at the archive's
// root, without its .git folder or any owner, and refuses a folder that holds a link.
func TestADistributionIsPackedFromItsFolder(t *testing.T) {
	folder := t.TempDir()
	for name, text := range map[string]string{"distribution.yaml": "name: sample\n", "skills/one/SKILL.md": "# One\n",
		".git/HEAD": "ref: refs/heads/main\n"} {
		path := filepath.Join(folder, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var packed bytes.Buffer
	if err := PackDistribution(&packed, folder); err != nil {
		t.Fatal(err)
	}
	zipped, err := gzip.NewReader(&packed)
	if err != nil {
		t.Fatal(err)
	}
	members := map[string]string{}
	archive := tar.NewReader(zipped)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Uname != "" || header.Gname != "" || header.Uid != 0 || header.Gid != 0 {
			t.Errorf("%s carries the owner %s:%s", header.Name, header.Uname, header.Gname)
		}
		data, _ := io.ReadAll(archive)
		members[header.Name] = string(data)
	}
	want := map[string]string{"distribution.yaml": "name: sample\n", "skills/": "", "skills/one/": "", "skills/one/SKILL.md": "# One\n"}
	if len(members) != len(want) {
		t.Errorf("the archive holds %q, want %q", members, want)
	}
	for name, text := range want {
		if members[name] != text {
			t.Errorf("the archive's %s holds %q, want %q", name, members[name], text)
		}
	}
	// A Windows account that may not make symbolic links makes a junction, which a distribution refuses as well.
	linked := filepath.Join(folder, "skills", "linked")
	if err := os.Symlink(filepath.Join(folder, "skills", "one"), linked); err != nil {
		if err := fsx.LinkJunction(filepath.Join(folder, "skills", "one"), "", linked); err != nil {
			t.Fatalf("neither a link nor a junction could be made: %v", err)
		}
	}
	if err := PackDistribution(io.Discard, folder); err == nil || !strings.Contains(err.Error(), "link") {
		t.Errorf("PackDistribution() of a folder with a link = %v, want a refusal", err)
	}
}
