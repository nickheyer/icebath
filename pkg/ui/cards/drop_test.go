package cards

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/gen2brain/avif"
	"golang.org/x/image/bmp"

	"github.com/nickheyer/icebath/v2/internal/images/imagestest"
)

// TestDroppedImagesItCannotReadAreRefused drops AVIF files with boxes that make the AVIF reader panic and a PNG with a header that declares
// 65535x65535 pixels, and expects each refused with an error and no attachment.
func TestDroppedImagesItCannotReadAreRefused(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string][]byte{"broken.avif": imagestest.EmptyPitm(), "wrapped.avif": imagestest.WrappedBox(),
		"huge.png": imagestest.PNGHeader(65535, 65535)} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := inspect(path); err == nil {
			t.Errorf("%s: inspect returned no error", name)
		}
		if attached, err := readImage(path); err == nil || attached.Data != nil {
			t.Errorf("%s: readImage = %d bytes, %v, want an error", name, len(attached.Data), err)
		}
	}
}

// TestDroppedImagesKeepTheirFormats verifies that a dropped PNG is attached as it is and a dropped BMP is converted to PNG.
func TestDroppedImagesKeepTheirFormats(t *testing.T) {
	dir := t.TempDir()
	img := image.NewNRGBA(image.Rect(0, 0, 5, 4))
	var asPNG, asBMP bytes.Buffer
	if err := png.Encode(&asPNG, img); err != nil {
		t.Fatal(err)
	}
	if err := bmp.Encode(&asBMP, img); err != nil {
		t.Fatal(err)
	}
	shot, bitmap := filepath.Join(dir, "shot.png"), filepath.Join(dir, "shot.bmp")
	if err := os.WriteFile(shot, asPNG.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bitmap, asBMP.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if format, width, height, err := inspect(bitmap); err != nil || format != "bmp" || width != 5 || height != 4 {
		t.Errorf("inspect(BMP) = %q, %d, %d, %v, want bmp, 5, 4", format, width, height, err)
	}
	if attached, err := readImage(shot); err != nil || attached.MediaType != "image/png" || !bytes.Equal(attached.Data, asPNG.Bytes()) {
		t.Errorf("readImage(PNG) = %q, %v, want the PNG as it is", attached.MediaType, err)
	}
	attached, err := readImage(bitmap)
	if err != nil || attached.MediaType != "image/png" {
		t.Fatalf("readImage(BMP) = %q, %v, want a PNG", attached.MediaType, err)
	}
	if config, err := png.DecodeConfig(bytes.NewReader(attached.Data)); err != nil || config.Width != 5 || config.Height != 4 {
		t.Errorf("readImage(BMP) wrote %+v, %v, want a 5x4 PNG", config, err)
	}
}

// TestDroppedAVIFIsConvertedToPNG verifies that a dropped AVIF, which the server's attach path takes, is attached as a PNG of its size.
func TestDroppedAVIFIsConvertedToPNG(t *testing.T) {
	var encoded bytes.Buffer
	if err := avif.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 6, 4))); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "photo.avif")
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if format, width, height, err := inspect(path); err != nil || format != "avif" || width != 6 || height != 4 {
		t.Errorf("inspect(AVIF) = %q, %d, %d, %v, want avif, 6, 4", format, width, height, err)
	}
	attached, err := readAttachment(path, "")
	if err != nil || attached.MediaType != "image/png" {
		t.Fatalf("readAttachment(AVIF) = %q, %v, want a PNG", attached.MediaType, err)
	}
	if config, err := png.DecodeConfig(bytes.NewReader(attached.Data)); err != nil || config.Width != 6 || config.Height != 4 {
		t.Errorf("readAttachment(AVIF) wrote %+v, %v, want a 6x4 PNG", config, err)
	}
}

// TestDroppedPathsThatAreNotFilesAreRefused drops a folder, and a device outside Windows, as an image and as a file, and expects each
// refused without a read.
func TestDroppedPathsThatAreNotFilesAreRefused(t *testing.T) {
	paths := []string{t.TempDir()}
	if runtime.GOOS != "windows" {
		paths = append(paths, "/dev/zero")
	}
	for _, path := range paths {
		if _, _, _, err := inspect(path); err == nil {
			t.Errorf("inspect(%s) returned no error", path)
		}
		if attached, err := readAttachment(path, "text/plain"); err == nil || attached.Data != nil {
			t.Errorf("readAttachment(%s) = %d bytes, %v, want an error", path, len(attached.Data), err)
		}
	}
}

func TestAttachmentRejectsDeviceSymlinkAndOversizedFile(t *testing.T) {
	dir := t.TempDir()
	if runtime.GOOS != "windows" {
		link := filepath.Join(dir, "x.png")
		if err := os.Symlink("/dev/zero", link); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := inspect(link); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("inspect(symlink to /dev/zero) = %v, want not a regular file error", err)
		}
		if _, err := readImage(link); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("readImage(symlink to /dev/zero) = %v, want not a regular file error", err)
		}
		if _, err := readAttachment(link, "text/plain"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("readAttachment(symlink to /dev/zero) = %v, want not a regular file error", err)
		}
	}

	big := filepath.Join(dir, "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(21 << 20); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := inspect(big); err == nil || !strings.Contains(err.Error(), "Maximum") {
		t.Errorf("inspect(21 MiB) = %v, want size limit error", err)
	}
	if _, err := readAttachment(big, "application/octet-stream"); err == nil || !strings.Contains(err.Error(), "Maximum") {
		t.Errorf("readAttachment(21 MiB) = %v, want size limit error", err)
	}
}
