package gateway

import (
	"bytes"
	"image"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// TestShrunkRefusesImagesItCannotRead feeds the photo converter AVIF files with boxes that make the AVIF reader panic and a PNG past the
// conversion threshold with a header that declares 65535x65535 pixels, and expects each to be sent as it is.
func TestShrunkRefusesImagesItCannotRead(t *testing.T) {
	conn, _, _ := connected(t, &fake{t: t})
	b := conn.(*bot)
	dir := t.TempDir()
	for name, data := range map[string][]byte{
		"empty pitm AVIF":  imagestest.EmptyPitm(),
		"wrapped box AVIF": imagestest.WrappedBox(),
		"oversized PNG":    append(imagestest.PNGHeader(65535, 65535), make([]byte, shrinkFrom)...),
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := b.shrunk(path); ok || got != "" {
			os.Remove(got)
			t.Errorf("%s: shrunk() = %q, %v, want \"\", false", name, got, ok)
		}
	}
}

// TestShrunkConvertsLargePNGs verifies that a valid PNG past the conversion threshold is read and comes back as a JPEG of the same
// size.
func TestShrunkConvertsLargePNGs(t *testing.T) {
	conn, _, _ := connected(t, &fake{t: t})
	b := conn.(*bot)
	noise := rand.New(rand.NewPCG(1, 2))
	img := image.NewNRGBA(image.Rect(0, 0, 800, 800))
	for at := range img.Pix {
		img.Pix[at] = uint8(noise.Uint32())
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	if encoded.Len() < shrinkFrom {
		t.Fatalf("test PNG is %d bytes, want at least %d", encoded.Len(), shrinkFrom)
	}
	path := filepath.Join(t.TempDir(), "noise.png")
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := b.shrunk(path)
	if !ok {
		t.Fatal("shrunk() refused a valid PNG past the conversion threshold")
	}
	defer os.Remove(got)
	data, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("shrunk() wrote a file that is not a JPEG: %v", err)
	}
	if config.Width != 800 || config.Height != 800 {
		t.Errorf("shrunk() wrote a %dx%d JPEG, want 800x800", config.Width, config.Height)
	}
}

// TestShrunkReadsNoFileOverItsLimit feeds the photo converter a PNG padded past convertMost and expects it sent as it is, with the Go
// heap growing by less than 1 MiB, since the file is refused by its size before it is read.
func TestShrunkReadsNoFileOverItsLimit(t *testing.T) {
	conn, _, _ := connected(t, &fake{t: t})
	b := conn.(*bot)
	path := filepath.Join(t.TempDir(), "padded.png")
	if err := os.WriteFile(path, imagestest.PNGHeader(64, 64), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, convertMost+1); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, ok := b.shrunk(path)
	runtime.ReadMemStats(&after)
	if ok || got != "" {
		os.Remove(got)
		t.Errorf("shrunk() = %q, %v, want \"\", false", got, ok)
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew >= 1<<20 {
		t.Errorf("shrunk() allocated %d bytes for a file over convertMost", grew)
	}
}
