package server

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	backupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
)

// sentOnce verifies that send with the request ID request-a takes effect, that the same request sent again after undo put back what it
// changed gets the first answer and takes no effect, and that send with the request ID request-b and with none takes effect again. took
// reports whether the change is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), took func() bool, undo func()) {
	t.Helper()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if !took() {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if took() {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if !took() {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// noted keeps the notes file of a profile as state, so a quick snapshot has a file to hold.
type noted struct{}

func (noted) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "notes.md", Kind: backup.State, Title: "Notes"}}
}

// archived makes an archive through Create and returns its path.
func archived(t *testing.T, c backupv1connect.BackupServiceClient) string {
	t.Helper()
	made, err := c.Create(t.Context(), &backupv1.CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer made.Close()
	done, _ := finished(t, made.Receive)
	return done.GetArchive().GetPath()
}

// saved keeps the bytes of every file under dir and returns what writes them back.
func saved(t *testing.T, dir string) func() {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		files[path] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		for path, data := range files {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestBackupChangesAnswerARepeatOnce verifies, for every BackupService call that takes a request ID, that a request sent again with the
// same request ID gets the first answer and does nothing twice, also after what it changed was put back, and that the same request with
// another request ID, and with none, acts again.
func TestBackupChangesAnswerARepeatOnce(t *testing.T) {
	c, bk, _ := backupsIn(t)
	path := archived(t, c)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sentOnce(t, "Remove", func(id string) (*backupv1.RemoveResponse, error) {
		return c.Remove(t.Context(), &backupv1.RemoveRequest{Path: path, RequestId: id})
	}, func() bool {
		_, err := os.Stat(path)
		return errors.Is(err, fs.ErrNotExist)
	}, func() {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	})

	paths := []string{path}
	for _, suffix := range []string{"-2.zip", "-3.zip"} {
		copied := strings.TrimSuffix(path, ".zip") + suffix
		if err := os.WriteFile(copied, data, 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, copied)
	}
	archives := func() int {
		listed, err := bk.Archives()
		if err != nil {
			t.Fatal(err)
		}
		return len(listed)
	}
	sentOnce(t, "Prune", func(id string) (*backupv1.PruneResponse, error) {
		return c.Prune(t.Context(), &backupv1.PruneRequest{Keep: 1, RequestId: id})
	}, func() bool { return archives() < len(paths) }, func() {
		for _, copied := range paths {
			if err := os.WriteFile(copied, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})

	bk.Register(noted{})
	snapshots := func() int {
		listed, err := bk.Snapshots()
		if err != nil {
			t.Fatal(err)
		}
		return len(listed)
	}
	sentOnce(t, "Snapshot", func(id string) (*backupv1.SnapshotResponse, error) {
		return c.Snapshot(t.Context(), &backupv1.SnapshotRequest{Label: "repeat", RequestId: id})
	}, func() bool { return snapshots() > 0 }, func() {
		if err := os.RemoveAll(bk.SnapshotFolder()); err != nil {
			t.Fatal(err)
		}
	})

	made, err := c.Snapshot(t.Context(), &backupv1.SnapshotRequest{Label: "kept"})
	if err != nil || made.GetSnapshot().GetId() == "" {
		t.Fatalf("Snapshot = %v, %v, want a snapshot", made, err)
	}
	put := saved(t, bk.SnapshotFolder())
	sentOnce(t, "RemoveSnapshot", func(id string) (*backupv1.RemoveSnapshotResponse, error) {
		return c.RemoveSnapshot(t.Context(), &backupv1.RemoveSnapshotRequest{Id: made.GetSnapshot().GetId(), RequestId: id})
	}, func() bool { return snapshots() == 0 }, put)

	for range 2 {
		if _, err := c.Snapshot(t.Context(), &backupv1.SnapshotRequest{Label: "kept"}); err != nil {
			t.Fatal(err)
		}
	}
	held := snapshots()
	if held != 3 {
		t.Fatalf("the snapshot folder holds %d snapshots, want 3", held)
	}
	put = saved(t, bk.SnapshotFolder())
	sentOnce(t, "PruneSnapshots", func(id string) (*backupv1.PruneSnapshotsResponse, error) {
		return c.PruneSnapshots(t.Context(), &backupv1.PruneSnapshotsRequest{Keep: 1, RequestId: id})
	}, func() bool { return snapshots() < held }, put)
}

// TestUploadsAnswerARepeatOnce verifies that an Upload stream and an UploadPart call sent again with the same request ID, after the
// upload it made was taken away, get the first answer and store nothing, and that another request ID, and none, store a new upload.
func TestUploadsAnswerARepeatOnce(t *testing.T) {
	c, _, dir := backupsIn(t)
	path := archived(t, c)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	uploads := filepath.Join(dir, backup.UploadsFolder)
	stored := func() bool {
		entries, _ := os.ReadDir(uploads)
		return len(entries) > 0
	}
	cleared := func() {
		if err := os.RemoveAll(uploads); err != nil {
			t.Fatal(err)
		}
	}
	sentOnce(t, "Upload", func(id string) (*backupv1.UploadResponse, error) {
		stream, err := c.Upload(t.Context())
		if err != nil {
			return nil, err
		}
		// A server that answers from the first message alone reads no more, and the answer comes with CloseAndReceive.
		_ = stream.Send(&backupv1.UploadRequest{Chunk: data, RequestId: id})
		return stream.CloseAndReceive()
	}, stored, cleared)
	sentOnce(t, "UploadPart", func(id string) (*backupv1.UploadResponse, error) {
		return c.UploadPart(t.Context(), &backupv1.UploadPartRequest{Chunk: data[:len(data)/2], RequestId: id})
	}, stored, cleared)
}
