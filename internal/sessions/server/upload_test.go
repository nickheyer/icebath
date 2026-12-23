package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// uploadClient returns a client of srv's SessionService in this process.
func uploadClient(srv *service) sessionsv1connect.SessionServiceClient {
	services := connect.NewServer()
	srv.Mount(services)
	return sessionsv1connect.NewSessionServiceClient(connect.NewClient(connectinprocess.New(services)))
}

// uploadable returns the JSONL export of the session id, which holds a question and its answer, and the export's lowercase hexadecimal
// SHA-256.
func uploadable(t *testing.T, id string) ([]byte, string) {
	t.Helper()
	data, err := export.JSONL([]*sessionsv1.Transcript{{
		Session: &sessionsv1.Session{Id: id, Source: "cli", Created: timestamppb.New(time.Unix(1_700_000_000, 0))},
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Where did the export go?"},
			{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "It came back."}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:])
}

// restoredWith restores what request names through client and returns the lines the restore said and the message that ended it, or the
// error its stream ended with.
func restoredWith(t *testing.T, client sessionsv1connect.SessionServiceClient, request *sessionsv1.RestoreRequest) ([]string,
	*sessionsv1.RestoreResponse, error) {
	t.Helper()
	stream, err := client.Restore(t.Context(), request)
	if err != nil {
		return nil, nil, err
	}
	defer stream.Close()
	var lines []string
	var last *sessionsv1.RestoreResponse
	for {
		step, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return lines, last, nil
		}
		if err != nil {
			return lines, last, err
		}
		if step.GetLine() != "" {
			lines = append(lines, step.GetLine())
		}
		last = step
	}
}

// textsOf returns the texts of the messages the store keeps for the session id, oldest first.
func textsOf(t *testing.T, store sessions.Store, id string) []string {
	t.Helper()
	stored, err := store.Messages(t.Context(), id, sessions.All)
	if err != nil {
		t.Fatalf("Messages(%s) failed: %v", id, err)
	}
	var texts []string
	for _, message := range stored {
		texts = append(texts, message.GetText())
	}
	return texts
}

// TestARestoreTakesAnExportAClientUploaded verifies that a JSONL session export a client sends in a client stream is stored with its size
// and digest, that a restore of the upload restores its session with its messages and removes the upload, and that a restore of an upload
// that is used up, of an upload and a path at once, or of a name no upload has, and an empty upload, are refused and leave nothing.
func TestARestoreTakesAnExportAClientUploaded(t *testing.T) {
	srv, cfg, store := sqliteService(t)
	client := uploadClient(srv)
	data, sum := uploadable(t, "uploaded-session")
	stream, err := client.Upload(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range [][]byte{data[:7], data[7:]} {
		if err := stream.Send(&sessionsv1.UploadRequest{Chunk: chunk}); err != nil {
			t.Fatal(err)
		}
	}
	answer, err := stream.CloseAndReceive()
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	upload := answer.GetUpload()
	if len(upload) != 32 || answer.GetSize() != int64(len(data)) || answer.GetSha256() != sum || answer.GetExpires() <= time.Now().Unix() {
		t.Fatalf("Upload answered %v, want a fresh upload of %d bytes with the digest %s", answer, len(data), sum)
	}
	lines, last, err := restoredWith(t, client, &sessionsv1.RestoreRequest{Upload: upload})
	if err != nil || !last.GetDone() || last.GetFailed() || !slices.Contains(lines, "Restored 1 session into default.") {
		t.Fatalf("Restore of the upload ended with %v (%v), saying %q, want the session restored", last, err, lines)
	}
	if got := textsOf(t, store, "uploaded-session"); !slices.Equal(got, []string{"Where did the export go?", "It came back."}) {
		t.Errorf("the restored session holds %q, want the question and its answer", got)
	}
	uploads := filepath.Join(cfg.Dir(), sessions.UploadsFolder)
	if _, err := os.Stat(filepath.Join(uploads, upload)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the restore left its upload behind: %v", err)
	}
	if _, _, err := restoredWith(t, client, &sessionsv1.RestoreRequest{Upload: upload}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("a restore of the used upload = %v, want NotFound", err)
	}
	for _, refused := range []*sessionsv1.RestoreRequest{{Upload: upload, Path: filepath.Join(t.TempDir(), "backup.jsonl")},
		{Upload: "not-an-upload"}} {
		if _, _, err := restoredWith(t, client, refused); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("a restore of %v = %v, want InvalidArgument", refused, err)
		}
	}
	empty, err := client.Upload(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := empty.CloseAndReceive(); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("an empty upload = %v, want InvalidArgument", err)
	}
	if left, err := os.ReadDir(uploads); err != nil || len(left) > 0 {
		t.Errorf("the uploads folder holds %v (%v), want nothing after a used and a refused upload", left, err)
	}
}

// TestAnExportIsUploadedInPartsOnce verifies that a JSONL session export a client sends in unary parts is stored once: a part sent again
// after its answer was lost is not stored twice, a part at another offset and a first part that does not start at offset 0 are refused,
// the last part sent again is answered as it was, an empty upload and a gone one are refused, and a restore of the upload restores its
// session.
func TestAnExportIsUploadedInPartsOnce(t *testing.T) {
	srv, _, store := sqliteService(t)
	client := uploadClient(srv)
	data, sum := uploadable(t, "parted-session")
	part := func(request *sessionsv1.UploadPartRequest) (*sessionsv1.UploadResponse, error) {
		return client.UploadPart(t.Context(), request)
	}
	first, err := part(&sessionsv1.UploadPartRequest{Chunk: data[:10]})
	if err != nil || len(first.GetUpload()) != 32 || first.GetSize() != 10 || first.GetSha256() != "" {
		t.Fatalf("the first part = (%v, %v), want an upload holding 10 bytes", first, err)
	}
	upload := first.GetUpload()
	if again, err := part(&sessionsv1.UploadPartRequest{Upload: upload, Chunk: data[:10]}); err != nil || again.GetSize() != 10 {
		t.Errorf("the first part sent again = (%v, %v), want the upload still holding 10 bytes", again, err)
	}
	if _, err := part(&sessionsv1.UploadPartRequest{Upload: upload, Offset: 4, Chunk: data[10:]}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Errorf("a part at offset 4 = %v, want InvalidArgument", err)
	}
	ending := &sessionsv1.UploadPartRequest{Upload: upload, Offset: 10, Chunk: data[10:], Last: true}
	done, err := part(ending)
	if err != nil || done.GetUpload() != upload || done.GetSize() != int64(len(data)) || done.GetSha256() != sum {
		t.Fatalf("the last part = (%v, %v), want the upload of %d bytes with the digest %s", done, err, len(data), sum)
	}
	if lost, err := part(ending); err != nil || lost.GetSize() != done.GetSize() || lost.GetSha256() != sum {
		t.Errorf("the last part sent again = (%v, %v), want the answer it had", lost, err)
	}
	if _, err := part(&sessionsv1.UploadPartRequest{Offset: 3, Chunk: data}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a first part at offset 3 = %v, want InvalidArgument", err)
	}
	if _, err := part(&sessionsv1.UploadPartRequest{Last: true}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("an empty upload in one part = %v, want InvalidArgument", err)
	}
	if _, err := part(&sessionsv1.UploadPartRequest{Upload: strings.Repeat("a", 32), Chunk: data}); connect.CodeOf(err) !=
		connect.CodeNotFound {
		t.Errorf("a part of an upload that does not exist = %v, want NotFound", err)
	}
	lines, last, err := restoredWith(t, client, &sessionsv1.RestoreRequest{Upload: upload})
	if err != nil || !last.GetDone() || last.GetFailed() || !slices.Contains(lines, "Restored 1 session into default.") {
		t.Fatalf("Restore of the upload ended with %v (%v), saying %q, want the session restored", last, err, lines)
	}
	if got := textsOf(t, store, "parted-session"); len(got) != 2 {
		t.Errorf("the restored session holds %q, want its two messages", got)
	}
}
