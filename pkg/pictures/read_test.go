package pictures

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/gen2brain/avif"

	"github.com/nickheyer/icebath/v2/internal/images/imagestest"
)

// avifImage returns an AVIF encoding of an opaque width by height image.
func avifImage(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 0x30, 0x60, 0x90, 0xff
	}
	var out bytes.Buffer
	if err := avif.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestReadRefusesImagesItCannotDecode verifies that AVIF files with boxes that make the AVIF reader panic give an error rather than a
// panic, and that a PNG header declaring 65535x65535 pixels is measured from its header and refused before any pixel is decoded.
func TestReadRefusesImagesItCannotDecode(t *testing.T) {
	for name, data := range map[string][]byte{"empty pitm AVIF": imagestest.EmptyPitm(), "wrapped box AVIF": imagestest.WrappedBox()} {
		if _, _, _, err := Probe(data); err == nil {
			t.Errorf("Probe(%s) returned no error", name)
		}
		if _, _, err := Read(data, 1<<20); err == nil {
			t.Errorf("Read(%s) returned no error", name)
		}
		if _, err := Decode(data, 8, 8); err == nil {
			t.Errorf("Decode(%s) returned no error", name)
		}
	}
	huge := imagestest.PNGHeader(65535, 65535)
	if kind, width, height, err := Probe(huge); err != nil || kind != "png" || width != 65535 || height != 65535 {
		t.Errorf("Probe(PNG header) = %q, %d, %d, %v, want png, 65535, 65535", kind, width, height, err)
	}
	if _, _, err := Read(huge, 100_000_000); err == nil || !strings.Contains(err.Error(), "65535 by 65535") {
		t.Errorf("Read(PNG header) error = %v, want the pixel limit refusal", err)
	}
}

// TestReadKeepsImagesAsStored verifies that a valid PNG within the limit decodes at its own size with its format.
func TestReadKeepsImagesAsStored(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	img, kind, err := Read(encoded.Bytes(), 6)
	if err != nil || kind != "png" || img.Bounds().Dx() != 3 || img.Bounds().Dy() != 2 {
		t.Fatalf("Read() = %v, %q, %v, want a 3x2 png", img, kind, err)
	}
	if _, _, err := Read(encoded.Bytes(), 5); err == nil {
		t.Error("Read() decoded a 6-pixel image under a 5-pixel limit")
	}
}

// TestAVIFAndHEICAreRead verifies that a valid AVIF is probed, read within its pixel limit and drawn, as the server's attach path reads
// it, and that a HEIC is recognized by the brands of its ftyp box.
func TestAVIFAndHEICAreRead(t *testing.T) {
	data := avifImage(t, 6, 4)
	if kind, width, height, err := Probe(data); err != nil || kind != "avif" || width != 6 || height != 4 {
		t.Fatalf("Probe(AVIF) = %q, %d, %d, %v, want avif, 6, 4", kind, width, height, err)
	}
	img, kind, err := Read(data, 24)
	if err != nil || kind != "avif" || img.Bounds().Dx() != 6 || img.Bounds().Dy() != 4 {
		t.Fatalf("Read(AVIF) = %v, %q, %v, want a 6x4 avif", img, kind, err)
	}
	if r, _, _, a := img.At(1, 1).RGBA(); a != 0xffff || r == 0 {
		t.Errorf("Read(AVIF) pixel = %v, want the opaque color it was encoded with", color.NRGBAModel.Convert(img.At(1, 1)))
	}
	if _, _, err := Read(data, 23); err == nil {
		t.Error("Read(AVIF) decoded a 24-pixel image under a 23-pixel limit")
	}
	if drawn, err := Decode(data, 3, 3); err != nil || drawn.Bounds().Dx() != 3 || drawn.Bounds().Dy() != 2 {
		t.Errorf("Decode(AVIF, 3, 3) = %v, %v, want 3x2", drawn, err)
	}
	for _, brands := range []string{"heic\x00\x00\x00\x00mif1heic", "mif1\x00\x00\x00\x00mif1msf1"} {
		head := append([]byte("\x00\x00\x00\x18ftyp"), brands...)
		if got := format(head); got != "heic" {
			t.Errorf("format(ftyp %q) = %q, want heic", brands, got)
		}
	}
}
