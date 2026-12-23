package server

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	backupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
)

// backupsIn returns a backup service client over the in-process transport, for a settings folder holding the profile default with a
// note, with the backup host and the folder.
func backupsIn(t *testing.T) (backupv1connect.BackupServiceClient, *backup.Backup, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	bk := backup.New(cfg, profiles{cfg: cfg}, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("default"), "notes.md"), []byte("Default notes.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	services := connect.NewServer()
	backupv1connect.RegisterBackupServiceHandler(services, &service{config: cfg, backup: bk})
	return backupv1connect.NewBackupServiceClient(connect.NewClient(connectinprocess.New(services))), bk, dir
}

// hostileMember is the name a hostile archive gives a file outside the icebath folder: a bidirectional override and a C1 control
// sequence inside a name every file system takes.
const hostileMember = "outside/home/\xe2\x80\xaenotes\u009b2J.txt"

// hostile returns an archive nobody signed whose manifest chose names that carry escape sequences, control characters and
// bidirectional controls: its ID, its key, and a file outside the icebath folder, which a restore of such a backup parks.
func hostile(t *testing.T) []byte {
	t.Helper()
	payload := []byte("staged payload")
	sum := sha256.Sum256(payload)
	m := backup.Manifest{Format: 1, ID: "hostile\x1b[2J", Made: time.Now().UTC(), Reason: backup.ByHand, Key: "\x1b]0;owned\x07key",
		Version: "\x1b[31m9.9.9", Members: []backup.Entry{{Name: hostileMember, Size: int64(len(payload)), Mode: 0o600,
			Digest: hex.EncodeToString(sum[:]), Kind: backup.State.String()}}}
	manifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, file := range []struct {
		name string
		data []byte
	}{{"manifest.json", manifest}, {hostileMember, payload}} {
		w, err := zw.Create(file.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(file.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// sent uploads data through the Upload stream in small parts and returns what the server stored, checking its size and SHA-256.
func sent(t *testing.T, c backupv1connect.BackupServiceClient, data []byte) *backupv1.UploadResponse {
	t.Helper()
	stream, err := c.Upload(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for rest := data; len(rest) > 0; {
		part := rest[:min(len(rest), 97)]
		rest = rest[len(part):]
		if err := stream.Send(&backupv1.UploadRequest{Chunk: part}); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := stream.CloseAndReceive()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if stored.GetSize() != int64(len(data)) || stored.GetSha256() != hex.EncodeToString(sum[:]) || stored.GetUpload() == "" ||
		stored.GetExpires() <= time.Now().Unix() || stored.GetArchive() == nil {
		t.Fatalf("Upload = %+v, want size %d, the SHA-256 of the bytes, an ID, an expiry and the archive", stored, len(data))
	}
	return stored
}

// finished reads a backup task stream to its end and returns its Done and the lines it sent.
func finished(t *testing.T, receive func() (*backupv1.Event, error)) (*backupv1.Done, []string) {
	t.Helper()
	var done *backupv1.Done
	var lines []string
	for {
		event, err := receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if line := event.GetLine(); line != "" {
			lines = append(lines, line)
		}
		if event.GetDone() != nil {
			done = event.GetDone()
		}
	}
	if done == nil {
		t.Fatal("the task ended without a result")
	}
	return done, lines
}

// restoring runs a Restore and returns its Done.
func restoring(t *testing.T, c backupv1connect.BackupServiceClient, request *backupv1.RestoreRequest) *backupv1.Done {
	t.Helper()
	stream, err := c.Restore(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	done, _ := finished(t, stream.Receive)
	return done
}

// unsafe reports whether text holds a character a hostile archive uses to take over what shows it.
func unsafe(text string) bool {
	return strings.ContainsAny(text, "\x1b\x07\n\r\u009b\xe2\x80\xae")
}

// TestAHostileArchiveFromAClientIsRestoredWithoutItsControlSequences verifies that a client on another computer uploads an archive it
// holds, that the restore stops to ask for trust and keeps the upload for the request sent again, that every text of the answers is
// safe to show while the paths a client acts on stay as they are, and that the restore that wrote the backup used the upload up.
func TestAHostileArchiveFromAClientIsRestoredWithoutItsControlSequences(t *testing.T) {
	c, _, dir := backupsIn(t)
	stored := sent(t, c, hostile(t))
	described := stored.GetArchive()
	for _, text := range append([]string{described.GetName(), described.GetKey(), described.GetVersion(), described.GetProblem()},
		described.GetProfiles()...) {
		if unsafe(text) {
			t.Errorf("the uploaded archive is described with %q", text)
		}
	}
	if described.GetKey() != "key" || described.GetVersion() != "9.9.9" || described.GetSigner() != "unsigned" {
		t.Errorf("uploaded archive = %+v, want key %q, version %q and no signature", described, "key", "9.9.9")
	}

	asked := restoring(t, c, &backupv1.RestoreRequest{Upload: stored.GetUpload()})
	if !asked.GetUntrusted() || asked.GetKey() != "key" || len(asked.GetProblems()) != 1 || unsafe(asked.GetProblems()[0]) {
		t.Fatalf("restore of a backup nobody signed = %+v, want it to ask for trust with texts safe to show", asked)
	}

	done := restoring(t, c, &backupv1.RestoreRequest{Upload: stored.GetUpload(), Trust: true})
	if len(done.GetParked()) != 1 || done.GetStaging() == "" {
		t.Fatalf("restore with trust = %+v, want the file outside the icebath folder parked", done)
	}
	parked := done.GetParked()[0]
	for _, text := range append(append([]string{parked.GetSaid(), parked.GetReason(), done.GetStaging(), done.GetRelinked()},
		done.GetProblems()...), done.GetFewer()...) {
		if unsafe(text) {
			t.Errorf("the restore answered %q, which holds a control character", text)
		}
	}
	if !strings.Contains(parked.GetSaid(), "notes.txt") {
		t.Errorf("parked file said %q, want the name without its control sequence", parked.GetSaid())
	}
	if want := filepath.Join(dir, "\xe2\x80\xaenotes\u009b2J.txt"); parked.GetPath() != want {
		t.Errorf("parked path = %q, want the path on the server's computer as it is, %q", parked.GetPath(), want)
	}
	if got, err := os.ReadFile(parked.GetStaged()); err != nil || string(got) != "staged payload" {
		t.Errorf("staged file %q holds %q, %v, want the payload", parked.GetStaged(), got, err)
	}
	if strings.Contains(parked.GetStaged(), "\x1b") {
		t.Errorf("the staging folder %q is named for the hostile ID", parked.GetStaged())
	}

	again, err := c.Restore(t.Context(), &backupv1.RestoreRequest{Upload: stored.GetUpload(), Trust: true})
	if err == nil {
		defer again.Close()
		_, err = again.Receive()
	}
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("a restore of a used upload = %v, want not found", err)
	}
	both, err := c.Restore(t.Context(), &backupv1.RestoreRequest{Upload: stored.GetUpload(), Path: "1"})
	if err == nil {
		defer both.Close()
		_, err = both.Receive()
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a restore that names an upload and a path = %v, want invalid argument", err)
	}
}

// TestDoneOfARestoreIsSafeToShow verifies the conversion every restore answer goes through: the problems, the shrunken stores, the
// kept members and the parked sentences lose what an archive put in its names to take over whatever shows them, and the parked paths
// do not.
func TestDoneOfARestoreIsSafeToShow(t *testing.T) {
	done := restored(backup.Outcome{
		Written: 1,
		Failed:  []string{"shared/\x1b[2Jx: destination path is a directory"},
		Fewer:   []string{"shared/\x1b]8;;http://example.invalid\x07db has 1 note now, 2 before."},
		Kept:    []backup.KeptFile{{Member: "shared/\xe2\x80\xaelocal.key", How: backup.KeptLocal}, {Member: "shared/link", How: backup.KeptCopy}},
		Parked:  []backup.Parked{{Path: "/home/a/\x1b[2Jrc", Staged: "/data/restored-outside/b/rc", Reason: "Move it \x1b[5mby hand."}},
	})
	want := &backupv1.Done{Written: 1, Signer: "unsigned",
		Problems: []string{"shared/x: destination path is a directory"},
		Fewer:    []string{"shared/db has 1 note now, 2 before."},
		Kept:     []*backupv1.Kept{{Member: "shared/local.key", How: backup.KeptLocal}, {Member: "shared/link", How: backup.KeptCopy}},
		Parked: []*backupv1.Parked{{Path: "/home/a/\x1b[2Jrc", Staged: "/data/restored-outside/b/rc", Reason: "Move it by hand.",
			Said: "/home/a/rc is staged at /data/restored-outside/b/rc. Move it by hand."}},
	}
	_, want.Relinked = backup.Relinked([]backup.KeptFile{{How: backup.KeptCopy}})
	want.Staging = backup.Staging(1)
	got := []string{done.GetSigner(), strings.Join(done.GetProblems(), "|"), strings.Join(done.GetFewer(), "|"), done.GetRelinked(),
		done.GetStaging()}
	expected := []string{want.GetSigner(), strings.Join(want.GetProblems(), "|"), strings.Join(want.GetFewer(), "|"), want.GetRelinked(),
		want.GetStaging()}
	if strings.Join(got, "\n") != strings.Join(expected, "\n") {
		t.Errorf("Done texts =\n%q\nwant\n%q", got, expected)
	}
	if len(done.GetKept()) != 2 || done.GetKept()[0].GetMember() != "shared/local.key" || done.GetKept()[0].GetHow() != backup.KeptLocal ||
		done.GetKept()[1].GetHow() != backup.KeptCopy {
		t.Errorf("Done.kept = %v, want the members safe to show with how each was kept", done.GetKept())
	}
	if len(done.GetParked()) != 1 {
		t.Fatalf("Done.parked = %v, want one", done.GetParked())
	}
	parked, wanted := done.GetParked()[0], want.GetParked()[0]
	if parked.GetPath() != wanted.GetPath() || parked.GetStaged() != wanted.GetStaged() || parked.GetReason() != wanted.GetReason() ||
		parked.GetSaid() != wanted.GetSaid() {
		t.Errorf("Done.parked = %+v, want %+v", parked, wanted)
	}
}

// TestAClientDownloadsAnArchiveItMadeAndSendsItBackInParts verifies that a client elsewhere downloads an archive through the stream (the
// file and its description first, the bytes in order, a last message whose size and SHA-256 match the file on the server's computer),
// that no other file of that computer can be fetched this way, and that the archive comes back through UploadPart, which takes a part
// sent again, refuses one at the wrong offset, and ends with the same SHA-256.
func TestAClientDownloadsAnArchiveItMadeAndSendsItBackInParts(t *testing.T) {
	c, bk, dir := backupsIn(t)
	made, err := c.Create(t.Context(), &backupv1.CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	created, _ := finished(t, made.Receive)
	made.Close()
	path := created.GetArchive().GetPath()
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	stream, err := c.Download(t.Context(), &backupv1.DownloadRequest{Path: "1"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if first.GetFileName() != filepath.Base(path) || first.GetArchive().GetPath() != path || len(first.GetChunk()) > 0 {
		t.Fatalf("first download message = %+v, want the file name and the archive with no bytes", first)
	}
	var archive []byte
	var last *backupv1.DownloadResponse
	for {
		message, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if last != nil {
			t.Fatalf("download message after the closing one: %+v", message)
		}
		if message.GetSha256() != "" {
			last = message
			continue
		}
		archive = append(archive, message.GetChunk()...)
	}
	stream.Close()
	sum := sha256.Sum256(onDisk)
	if !bytes.Equal(archive, onDisk) || last == nil || last.GetSize() != int64(len(onDisk)) || last.GetSha256() != hex.EncodeToString(sum[:]) {
		t.Fatalf("downloaded %d bytes closing with %+v, want the %d bytes of the archive and their SHA-256", len(archive), last, len(onDisk))
	}

	for _, name := range []string{filepath.Join(dir, "profiles", "default", "notes.md"), bk.SnapshotFolder()} {
		refused, err := c.Download(t.Context(), &backupv1.DownloadRequest{Path: name})
		if err == nil {
			_, err = refused.Receive()
			refused.Close()
		}
		if err == nil {
			t.Errorf("Download of %s, which is no archive, = nil, want a refusal", name)
		}
	}

	third := len(archive) / 3
	start, err := c.UploadPart(t.Context(), &backupv1.UploadPartRequest{Chunk: archive[:third]})
	if err != nil || start.GetUpload() == "" || start.GetSize() != int64(third) {
		t.Fatalf("first UploadPart = %+v, %v, want an upload holding %d bytes", start, err, third)
	}
	id := start.GetUpload()
	if again, err := c.UploadPart(t.Context(), &backupv1.UploadPartRequest{Upload: id, Chunk: archive[:third]}); err != nil ||
		again.GetSize() != int64(third) {
		t.Fatalf("the first part sent again = %+v, %v, want it answered without being stored twice", again, err)
	}
	if _, err := c.UploadPart(t.Context(), &backupv1.UploadPartRequest{Upload: id, Offset: 1, Chunk: archive[third:]}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("a part at the wrong offset = %v, want invalid argument", err)
	}
	if _, err := c.UploadPart(t.Context(), &backupv1.UploadPartRequest{Upload: id, Offset: int64(third),
		Chunk: archive[third : 2*third]}); err != nil {
		t.Fatal(err)
	}
	ended, err := c.UploadPart(t.Context(), &backupv1.UploadPartRequest{Upload: id, Offset: int64(2 * third), Chunk: archive[2*third:],
		Last: true})
	if err != nil || ended.GetUpload() != id || ended.GetSize() != int64(len(archive)) || ended.GetSha256() != hex.EncodeToString(sum[:]) ||
		ended.GetArchive().GetSigner() != "own" {
		t.Fatalf("last UploadPart = %+v, %v, want the whole archive with its SHA-256, signed by this installation", ended, err)
	}
	verified, err := c.Verify(t.Context(), &backupv1.VerifyRequest{Upload: id})
	if err != nil {
		t.Fatal(err)
	}
	checked, _ := finished(t, verified.Receive)
	verified.Close()
	if len(checked.GetProblems()) != 0 || checked.GetSigner() != "own" {
		t.Fatalf("Verify of the upload = %+v, want an intact archive signed by this installation", checked)
	}
	if _, err := os.Stat(filepath.Join(dir, backup.UploadsFolder, id)); err != nil {
		t.Fatalf("the upload is gone after a Verify: %v, want it kept for a restore", err)
	}

	if _, err := c.UploadPart(t.Context(), &backupv1.UploadPartRequest{Chunk: []byte("not an archive"), Last: true}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("an upload that is no backup archive = %v, want invalid argument", err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, backup.UploadsFolder))
	if err != nil || len(entries) != 1 {
		t.Fatalf("uploads folder holds %v, %v, want only the archive that came back", entries, err)
	}
}
