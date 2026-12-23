package gateway

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/images"
	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// TestPreparedRefusesImagesItCannotRead prepares images with boxes that make the AVIF reader panic and a PNG with a header that declares
// 65535x65535 pixels, and expects an error for each, so the file goes out as a plain attachment.
func TestPreparedRefusesImagesItCannotRead(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string][]byte{"broken.avif": imagestest.EmptyPitm(), "wrapped.avif": imagestest.WrappedBox(),
		"huge.png": imagestest.PNGHeader(65535, 65535)} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if shown, small, err := (&client{}).prepared(path); err == nil {
			t.Errorf("%s: prepared() = %q, %.40q, want an error", name, shown, small)
		}
	}
}

// TestPreparedBoundsWhatItReads prepares a 15000x15000 PNG with image data that a decoder with no pixel bound would allocate, and a PNG
// padded past fetchLimit, and expects the pixel bound's *images.Bomb for the first and a refusal of the second, each while the Go heap
// grows by less than 1 MiB.
func TestPreparedBoundsWhatItReads(t *testing.T) {
	dir := t.TempDir()
	bomb := filepath.Join(dir, "bomb.png")
	if err := os.WriteFile(bomb, imagestest.PNGBomb(15000, 15000), 0o600); err != nil {
		t.Fatal(err)
	}
	padded := filepath.Join(dir, "padded.png")
	if err := os.WriteFile(padded, imagestest.PNGHeader(64, 64), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(padded, fetchLimit+1); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{bomb, padded} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, _, err := (&client{}).prepared(path)
		runtime.ReadMemStats(&after)
		if grew := after.TotalAlloc - before.TotalAlloc; grew >= 1<<20 {
			t.Errorf("prepared(%s) allocated %d bytes", filepath.Base(path), grew)
		}
		if err == nil {
			t.Errorf("prepared(%s) returned no error", filepath.Base(path))
		}
		if path == bomb && !errors.As(err, new(*images.Bomb)) {
			t.Errorf("prepared(bomb.png) = %v, want *images.Bomb", err)
		}
	}
}

// TestPreparedThumbnailsReadableImages verifies that a valid PNG is sent as it is with a JPEG thumbnail whose long edge is thumbSide.
func TestPreparedThumbnailsReadableImages(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 512, 256))); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	shown, small, err := (&client{}).prepared(path)
	if err != nil || shown != path {
		t.Fatalf("prepared() = %q, %v, want %q", shown, err, path)
	}
	thumb, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(small, "data:image/jpg;base64,"))
	if err != nil {
		t.Fatal(err)
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(thumb))
	if err != nil || config.Width != thumbSide || config.Height != thumbSide/2 {
		t.Errorf("thumbnail is %+v, %v, want %dx%d", config, err, thumbSide, thumbSide/2)
	}
}
