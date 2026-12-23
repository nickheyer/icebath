package pictures

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"github.com/gen2brain/avif"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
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
	if _, err := Decode(huge, 8, 8); err != ErrTooBig {
		t.Errorf("Decode(PNG header) error = %v, want ErrTooBig", err)
	}
	if _, _, err := Dimensions(huge); err != ErrTooBig {
		t.Errorf("Dimensions(PNG header) error = %v, want ErrTooBig", err)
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

// TestReadWeighsTheMemoryADecodeTakes verifies that Read judges an image by the memory its decode takes, not only by its pixel count:
// a 16-bit PNG takes 8 bytes a pixel and a progressive JPEG five times its samples, so either is refused at a pixel limit that admits
// the same pixels in an 8-bit PNG or a baseline JPEG, and read once the limit covers its memory.
func TestReadWeighsTheMemoryADecodeTakes(t *testing.T) {
	var deep bytes.Buffer
	if err := png.Encode(&deep, image.NewNRGBA64(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Read(deep.Bytes(), 6); err == nil || !strings.Contains(err.Error(), "takes more memory") {
		t.Errorf("Read(16-bit PNG, 6) error = %v, want the decode memory refusal", err)
	}
	if img, kind, err := Read(deep.Bytes(), 12); err != nil || kind != "png" || img.Bounds().Dx() != 3 {
		t.Errorf("Read(16-bit PNG, 12) = %v, %q, %v, want the 3x2 png", img, kind, err)
	}

	var baseline bytes.Buffer
	if err := jpeg.Encode(&baseline, image.NewGray(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Read(baseline.Bytes(), 64); err != nil {
		t.Errorf("Read(baseline gray JPEG, 64) error = %v, want it read", err)
	}
	progressive := bytes.Clone(baseline.Bytes())
	marked := false
	for off := 2; off+4 <= len(progressive) && progressive[off] == 0xff; off += 2 + int(binary.BigEndian.Uint16(progressive[off+2:])) {
		if progressive[off+1] == 0xc0 {
			progressive[off+1], marked = 0xc2, true
			break
		}
	}
	if !marked {
		t.Fatal("the baseline JPEG has no SOF0 marker to mark progressive")
	}
	if _, _, err := Read(progressive, 64); err == nil || !strings.Contains(err.Error(), "takes more memory") {
		t.Errorf("Read(progressive gray JPEG, 64) error = %v, want the decode memory refusal", err)
	}
	if _, _, err := Read(progressive, 80); err != nil && strings.Contains(err.Error(), "takes more memory") {
		t.Errorf("Read(progressive gray JPEG, 80) error = %v, want no decode memory refusal at five bytes a pixel", err)
	}
}

// TestAVIFAndHEICAreRead verifies that a valid AVIF is probed, read within the memory its decode takes and drawn, as the server's
// attach path reads it, and that a HEIC is recognized by the brands of its ftyp box.
func TestAVIFAndHEICAreRead(t *testing.T) {
	data := avifImage(t, 6, 4)
	if kind, width, height, err := Probe(data); err != nil || kind != "avif" || width != 6 || height != 4 {
		t.Fatalf("Probe(AVIF) = %q, %d, %d, %v, want avif, 6, 4", kind, width, height, err)
	}
	// An AVIF decode holds its planes beside the image, 8 bytes a pixel, so 24 pixels need the memory of 48 at 4 bytes.
	img, kind, err := Read(data, 48)
	if err != nil || kind != "avif" || img.Bounds().Dx() != 6 || img.Bounds().Dy() != 4 {
		t.Fatalf("Read(AVIF) = %v, %q, %v, want a 6x4 avif", img, kind, err)
	}
	if r, _, _, a := img.At(1, 1).RGBA(); a != 0xffff || r == 0 {
		t.Errorf("Read(AVIF) pixel = %v, want the opaque color it was encoded with", color.NRGBAModel.Convert(img.At(1, 1)))
	}
	if _, _, err := Read(data, 23); err == nil {
		t.Error("Read(AVIF) decoded a 24-pixel image under a 23-pixel limit")
	}
	if _, _, err := Read(data, 47); err == nil || !strings.Contains(err.Error(), "takes more memory") {
		t.Errorf("Read(AVIF, 47) error = %v, want the decode memory refusal", err)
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

// rotatedJPEG returns a JPEG of a width by height image whose EXIF orientation says to turn it by turn (1 to 8), the way a phone
// stores a photo taken upright.
func rotatedJPEG(t *testing.T, width, height int, turn uint16) []byte {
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

// TestDecodeTurnsPhotosUpright verifies that Decode and Dimensions apply the EXIF orientation a JPEG carries: a 4x2 photo marked to
// turn by 90 degrees comes out 2x4, scaled within the box asked for, while Probe keeps reporting the size as stored.
func TestDecodeTurnsPhotosUpright(t *testing.T) {
	data := rotatedJPEG(t, 4, 2, 6)
	if got := orientation("jpeg", data); got != 6 {
		t.Fatalf("orientation = %d, want 6", got)
	}
	if kind, width, height, err := Probe(data); err != nil || kind != "jpeg" || width != 4 || height != 2 {
		t.Errorf("Probe(turned JPEG) = %q, %d, %d, %v, want jpeg, 4, 2", kind, width, height, err)
	}
	if width, height, err := Dimensions(data); err != nil || width != 2 || height != 4 {
		t.Errorf("Dimensions(turned JPEG) = %d, %d, %v, want 2, 4", width, height, err)
	}
	if drawn, err := Decode(data, 0, 0); err != nil || drawn.Bounds().Dx() != 2 || drawn.Bounds().Dy() != 4 {
		t.Errorf("Decode(turned JPEG) = %v, %v, want 2x4", drawn, err)
	}
	if drawn, err := Decode(data, 1, 2); err != nil || drawn.Bounds().Dx() != 1 || drawn.Bounds().Dy() != 2 {
		t.Errorf("Decode(turned JPEG, 1, 2) = %v, %v, want 1x2", drawn, err)
	}
	if drawn, err := Decode(rotatedJPEG(t, 4, 2, 1), 0, 0); err != nil || drawn.Bounds().Dx() != 4 || drawn.Bounds().Dy() != 2 {
		t.Errorf("Decode(upright JPEG) = %v, %v, want 4x2", drawn, err)
	}
}
