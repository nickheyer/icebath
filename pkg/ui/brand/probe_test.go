package brand

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/gen2brain/avif"
	"golang.org/x/image/tiff"

	"github.com/nickheyer/icebath/v2/internal/images/imagestest"
)

// allocated returns the bytes the Go heap allocated while fn ran.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestProbeRefusesImagesItCannotRead configures AVIF files with boxes that make the AVIF reader panic and a PNG with a header that declares
// 65535x65535 pixels, and expects Probe and load to refuse each with the message for its case.
func TestProbeRefusesImagesItCannotRead(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct {
		data []byte
		why  string
	}{
		"broken.avif":  {imagestest.EmptyPitm(), "broken.avif could not be read: "},
		"wrapped.avif": {imagestest.WrappedBox(), "wrapped.avif could not be read: "},
		"huge.png":     {imagestest.PNGHeader(65535, 65535), "is too large (65535x65535 pixels)"},
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, c.data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Probe(path); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("Probe(%s) error = %v, want substring %q", name, err, c.why)
		}
		if _, err := load(path); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("load(%s) error = %v, want substring %q", name, err, c.why)
		}
	}
}

// TestProbeTakesAVIF configures a valid AVIF and expects Probe to accept it and load to decode it at its size.
func TestProbeTakesAVIF(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 8, 6))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	var encoded bytes.Buffer
	if err := avif.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "art.avif")
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Probe(path); err != nil {
		t.Errorf("Probe(art.avif) = %v, want nil", err)
	}
	if loaded, err := load(path); err != nil || loaded.Rect.Dx() != 8 || loaded.Rect.Dy() != 6 {
		t.Errorf("load(art.avif) = %v, %v, want an 8x6 image", loaded, err)
	}
}

// TestProbeReadsOnlyWhatItNeeds configures image files that would cost a whole read and expects Probe to settle each from at most its
// first headBytes: a file past mostBytes and anything other than a regular file are refused before any read, and a valid PNG padded
// to 64 MB is accepted from its header.
func TestProbeReadsOnlyWhatItNeeds(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte, size int64) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
		return path
	}
	var small bytes.Buffer
	if err := png.Encode(&small, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	over := write("over.png", imagestest.PNGHeader(4, 4), mostBytes+1)
	var err error
	if n := allocated(func() { err = Probe(over) }); n >= 1<<20 {
		t.Errorf("Probe of a file past mostBytes allocated %d bytes", n)
	}
	if want := "is too large (257 MB)"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Probe of a file past mostBytes = %v, want substring %q", err, want)
	}
	padded := write("padded.png", small.Bytes(), 64<<20)
	if n := allocated(func() { err = Probe(padded) }); n >= 4<<20 {
		t.Errorf("Probe of a 64 MB file allocated %d bytes, want only its header read", n)
	}
	if err != nil {
		t.Errorf("Probe of a valid PNG padded to 64 MB = %v, want nil", err)
	}
	if loaded, err := load(padded); err != nil || loaded.Rect.Dx() != 4 {
		t.Errorf("load of a valid PNG padded to 64 MB = %v, %v, want a 4x4 image", loaded, err)
	}
	others := []string{dir}
	if runtime.GOOS != "windows" {
		others = append(others, "/dev/zero")
	}
	for _, path := range others {
		if err := Probe(path); err == nil || !strings.Contains(err.Error(), "is not an image file") {
			t.Errorf("Probe(%s) = %v, want the not-a-file refusal", path, err)
		}
	}
	if _, err := load(dir); err == nil || !strings.Contains(err.Error(), "is not an image file") {
		t.Errorf("load(%s) = %v, want the not-a-file refusal", dir, err)
	}

	plain := filepath.Join(dir, "plain.bin")
	if err := os.WriteFile(plain, bytes.Repeat([]byte{'x'}, headBytes*4), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := allocated(func() { err = Probe(plain) }); n >= 2*headBytes {
		t.Errorf("Probe of a non-image allocated %d bytes, want less than %d", n, 2*headBytes)
	}
	if want := "is not a PNG, JPEG, GIF, WebP, BMP, TIFF, ICO, AVIF or HEIC image"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Probe(plain.bin) = %v, want substring %q", err, want)
	}

	var lateTIFF bytes.Buffer
	if err := tiff.Encode(&lateTIFF, image.NewRGBA(image.Rect(0, 0, 512, 513)), nil); err != nil {
		t.Fatal(err)
	}
	rawTIFF := lateTIFF.Bytes()
	if ifd := binary.LittleEndian.Uint32(rawTIFF[4:8]); ifd <= headBytes {
		t.Fatalf("expected TIFF IFD offset past %d, got %d", headBytes, ifd)
	}
	tiffPath := filepath.Join(dir, "late.tiff")
	if err := os.WriteFile(tiffPath, rawTIFF, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Probe(tiffPath); err != nil {
		t.Errorf("Probe(late.tiff) = %v, want nil", err)
	}
}
