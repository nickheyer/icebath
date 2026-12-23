package server

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/gen2brain/avif"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	localconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/config"
	localterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/terminal"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	generatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// turnedJPEG returns a JPEG of a white width by height image whose EXIF orientation says to turn it by turn (1 to 8), the way a phone
// stores a photo taken upright.
func turnedJPEG(t *testing.T, width, height int, turn uint16) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	// TIFF header, one IFD entry (orientation, SHORT, count 1), no next IFD.
	tiff := []byte("II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00")
	binary.LittleEndian.PutUint16(tiff[18:], turn)
	segment := append([]byte("Exif\x00\x00"), tiff...)
	app1 := append([]byte{0xff, 0xe1, 0, 0}, segment...)
	binary.BigEndian.PutUint16(app1[2:], uint16(2+len(segment)))
	return append(append([]byte{0xff, 0xd8}, app1...), plain.Bytes()[2:]...)
}

// previewed is what a Preview stream sent: the sizes and types of its first message, the PNG decoded, and its expired sentence.
type previewed struct {
	first   *generatev1.PreviewResponse
	img     image.Image
	expired string
}

// TestPreviewShowsImagesTheSessionReads verifies that GenerateService.Preview decodes an image of the session's own folder or of the
// profile's media folders on the server, turns a photo upright by its EXIF orientation, fits it in the box asked for, and streams it as
// PNG; that it refuses a file outside those places, a path with a ".." element and a session the profile does not have; and that a
// file that no longer exists answers with expired set.
func TestPreviewShowsImagesTheSessionReads(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	points := hooks.New(cfg)
	stores := sessions.New(cfg, points)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	host := terminal.New(cfg, points)
	localconfig.Register(cfg)
	localterminal.Register(&host.Registry, nil, nil)
	srv := server.New(cfg)
	Register(&srv.Registry, cfg, generation.New(cfg), nil, &tools.Journal{Name: "test"}, &stores.Registry, host, &tools.Registry{})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = host.Close()
		cfg.Close()
	})

	folder := filepath.Join(dir, "project")
	media := filepath.Join(cfg.ProfileDir("default"), "cache", "generated")
	for _, made := range []string{folder, media} {
		if err := os.MkdirAll(made, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(folder, "photo.jpg"), turnedJPEG(t, 4, 2, 6), 0o600); err != nil {
		t.Fatal(err)
	}
	art := image.NewNRGBA(image.Rect(0, 0, 6, 4))
	for i := 0; i < len(art.Pix); i += 4 {
		art.Pix[i], art.Pix[i+1], art.Pix[i+2], art.Pix[i+3] = 0x30, 0x60, 0x90, 0xff
	}
	var encoded bytes.Buffer
	if err := avif.Encode(&encoded, art); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(media, "made.avif"), encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "elsewhere.jpg"), turnedJPEG(t, 4, 2, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := stores.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(t.Context(), &sessionsv1.Session{Id: "s1", Profile: "default", Source: "cli", Directory: folder}); err != nil {
		t.Fatal(err)
	}

	client := generatev1connect.NewGenerateServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	preview := func(session, path string, width, height int32) (previewed, error) {
		t.Helper()
		stream, err := client.Preview(t.Context(), &generatev1.PreviewRequest{SessionId: session, Path: path, Width: width, Height: height})
		if err != nil {
			return previewed{}, err
		}
		defer stream.Close()
		var got previewed
		var data []byte
		for {
			part, err := stream.Receive()
			if err != nil {
				return previewed{}, err
			}
			if got.first == nil {
				got.first = part
			}
			got.expired = part.GetExpired()
			data = append(data, part.GetData()...)
			if part.GetDone() {
				break
			}
		}
		if got.expired == "" {
			if got.img, err = png.Decode(bytes.NewReader(data)); err != nil {
				t.Fatalf("Preview(%s) sent no PNG: %v", path, err)
			}
		}
		return got, nil
	}

	photo, err := preview("s1", "photo.jpg", 0, 0)
	if err != nil {
		t.Fatalf("Preview(photo.jpg) failed: %v", err)
	}
	if b := photo.img.Bounds(); b.Dx() != 2 || b.Dy() != 4 || photo.first.GetWidth() != 2 || photo.first.GetHeight() != 4 ||
		photo.first.GetSourceWidth() != 2 || photo.first.GetSourceHeight() != 4 || photo.first.GetSourceType() != "image/jpeg" ||
		photo.first.GetMimeType() != "image/png" {
		t.Errorf("Preview(photo.jpg) = %v with %+v, want the photo upright at 2x4", b, photo.first)
	}
	made, err := preview("s1", filepath.Join(media, "made.avif"), 3, 3)
	if err != nil {
		t.Fatalf("Preview(made.avif) failed: %v", err)
	}
	if b := made.img.Bounds(); b.Dx() != 3 || b.Dy() != 2 || made.first.GetSourceWidth() != 6 || made.first.GetSourceHeight() != 4 {
		t.Errorf("Preview(made.avif, 3, 3) = %v with %+v, want 3x2 of a 6x4 image", b, made.first)
	}
	for _, path := range []string{filepath.Join(dir, "elsewhere.jpg"), "../elsewhere.jpg", filepath.Join(media, "..", "..", "..", "elsewhere.jpg")} {
		if _, err := preview("s1", path, 0, 0); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("Preview(%s) error = %v, want PermissionDenied", path, err)
		}
	}
	if _, err := preview("nosuch", "photo.jpg", 0, 0); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Preview of a session the profile does not have: error = %v, want NotFound", err)
	}
	if gone, err := preview("s1", "gone.png", 0, 0); err != nil || gone.expired == "" {
		t.Errorf("Preview(gone.png) = %+v, %v, want expired set", gone, err)
	}
}
