package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// archivesIn returns a profile service client over the in-process transport for a settings folder holding the profiles default and
// spare, with a note in spare so its archive has one top-level folder.
func archivesIn(t *testing.T) (profilev1connect.ProfileServiceClient, *profile.Profiles) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	profiles := profile.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "spare"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cfg.ProfileDir("spare"), "notes.md"), []byte("Spare notes.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	services := connect.NewServer()
	profilev1connect.RegisterProfileServiceHandler(services, &service{profiles: profiles})
	return profilev1connect.NewProfileServiceClient(connect.NewClient(connectinprocess.New(services))), profiles
}

// download reads a whole export stream and checks its framing: the names first, the bytes in order, and a last message whose size
// and SHA-256 match the bytes.
func download(t *testing.T, c profilev1connect.ProfileServiceClient, name string) ([]byte, string) {
	t.Helper()
	stream, err := c.Export(t.Context(), &profilev1.ExportRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if first.GetName() != name || !strings.HasSuffix(first.GetFileName(), ".tar.gz") || len(first.GetChunk()) > 0 {
		t.Fatalf("first export message = %+v, want the profile and a .tar.gz file name with no bytes", first)
	}
	var archive []byte
	var last *profilev1.ExportResponse
	for {
		message, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if last != nil {
			t.Fatalf("export message after the closing one: %+v", message)
		}
		if message.GetSha256() != "" {
			last = message
			continue
		}
		archive = append(archive, message.GetChunk()...)
	}
	sum := sha256.Sum256(archive)
	if last == nil || last.GetSize() != int64(len(archive)) || last.GetSha256() != hex.EncodeToString(sum[:]) {
		t.Fatalf("closing export message = %+v, want size %d and the SHA-256 of the bytes", last, len(archive))
	}
	return archive, first.GetFileName()
}

// upload sends data in small parts and returns the upload it made, checking the size and SHA-256 the server stored.
func upload(t *testing.T, c profilev1connect.ProfileServiceClient, data []byte) string {
	t.Helper()
	stream, err := c.Upload(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for rest := data; len(rest) > 0; {
		part := rest[:min(len(rest), 7)]
		rest = rest[len(part):]
		if err := stream.Send(&profilev1.UploadRequest{Chunk: part}); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := stream.CloseAndReceive()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if stored.GetSize() != int64(len(data)) || stored.GetSha256() != hex.EncodeToString(sum[:]) || stored.GetUpload() == "" ||
		stored.GetExpires() == 0 {
		t.Fatalf("Upload = %+v, want size %d, the SHA-256 of the bytes, an ID and an expiry", stored, len(data))
	}
	return stored.GetUpload()
}

// packed returns a .tar.gz holding files under the folder top, or at the archive root when top is empty.
func packed(t *testing.T, top string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, text := range files {
		if top != "" {
			name = top + "/" + name
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(text)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestAProfileArchiveGoesToAClientAndComesBackThroughStreams verifies that a client on another computer downloads an export through the
// stream and imports it again through an upload, which the import uses up, so the server never reads the client's disk.
func TestAProfileArchiveGoesToAClientAndComesBackThroughStreams(t *testing.T) {
	c, profiles := archivesIn(t)
	archive, _ := download(t, c, "spare")
	id := upload(t, c, archive)
	imported, err := c.Import(t.Context(), &profilev1.ImportRequest{Upload: id, Name: "copy"})
	if err != nil {
		t.Fatal(err)
	}
	if imported.GetName() != "copy" {
		t.Fatalf("Import = %+v, want the profile copy", imported)
	}
	notes, err := os.ReadFile(filepath.Join(profiles.Dir("copy"), "notes.md"))
	if err != nil || string(notes) != "Spare notes.\n" {
		t.Fatalf("copy/notes.md = %q, %v, want the note of spare", notes, err)
	}
	if _, err := c.Import(t.Context(), &profilev1.ImportRequest{Upload: id, Name: "again"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("a second Import of a used upload = %v, want not found", err)
	}
	if _, err := c.Import(t.Context(), &profilev1.ImportRequest{Upload: "../spare", Name: "again"}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Import of an upload name no upload has = %v, want invalid argument", err)
	}
	if _, err := c.Import(t.Context(), &profilev1.ImportRequest{Upload: id, Archive: archive}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Import with both an archive and an upload = %v, want invalid argument", err)
	}
}

// TestADistributionFromTheClientsFolderPlansAndInstallsFromOneUpload verifies that a distribution packed on the client's computer plans
// from the archive in the request and from an upload, that the plan keeps the upload for the install, that the install uses it up, and
// that an update of such a profile says the archive cannot be fetched again.
func TestADistributionFromTheClientsFolderPlansAndInstallsFromOneUpload(t *testing.T) {
	c, profiles := archivesIn(t)
	ctx := t.Context()
	inline := packed(t, "", map[string]string{profile.ManifestFile: "name: research\n", "SOUL.md": "Research persona.\n"})
	planned, err := c.Plan(ctx, &profilev1.PlanRequest{Archive: inline})
	if err != nil {
		t.Fatal(err)
	}
	if planned.GetPlan().GetManifest().GetName() != "research" || planned.GetPlan().GetExisting() {
		t.Fatalf("Plan of the archive = %+v, want a new profile research", planned.GetPlan())
	}
	folder := packed(t, "dist", map[string]string{profile.ManifestFile: "name: research\n", "SOUL.md": "Research persona.\n"})
	id := upload(t, c, folder)
	if _, err := c.Plan(ctx, &profilev1.PlanRequest{Upload: id}); err != nil {
		t.Fatalf("Plan of the upload = %v", err)
	}
	installed, err := c.Install(ctx, &profilev1.InstallRequest{Upload: id})
	if err != nil {
		t.Fatalf("Install of the upload a plan kept = %v", err)
	}
	if source := installed.GetPlan().GetManifest().GetSource(); !strings.HasPrefix(source, profile.UploadedSource) {
		t.Fatalf("installed source = %q, want one beginning %q", source, profile.UploadedSource)
	}
	soul, err := os.ReadFile(filepath.Join(profiles.Dir("research"), "SOUL.md"))
	if err != nil || string(soul) != "Research persona.\n" {
		t.Fatalf("research/SOUL.md = %q, %v, want the distribution's persona", soul, err)
	}
	if _, err := c.Install(ctx, &profilev1.InstallRequest{Upload: id, Force: true}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("a second Install of a used upload = %v, want not found", err)
	}
	if _, err := c.Update(ctx, &profilev1.UpdateRequest{Name: "research"}); err == nil ||
		!strings.Contains(err.Error(), "an archive a client sent, which icebath cannot fetch again") {
		t.Fatalf("Update of an uploaded distribution = %v, want the refusal that names the archive", err)
	}
	if _, err := c.Plan(ctx, &profilev1.PlanRequest{Source: profiles.Dir("research"), Archive: inline}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Plan with a source and an archive = %v, want invalid argument", err)
	}
	if _, err := c.Plan(ctx, &profilev1.PlanRequest{}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Plan with nothing to plan = %v, want invalid argument", err)
	}
	empty := packed(t, "", map[string]string{"README.md": "Nothing here.\n"})
	if _, err := c.Plan(ctx, &profilev1.PlanRequest{Archive: empty}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Plan of an archive without a manifest = %v, want invalid argument", err)
	}
}
