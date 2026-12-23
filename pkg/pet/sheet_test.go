package pet

import (
	"bytes"
	"image"
	"image/png"
	"testing"

	"github.com/gen2brain/avif"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// TestSheetsRefuseImagesTheyCannotRead feeds Decode and Thumb AVIF files with boxes that make the AVIF reader panic and a PNG header
// declaring 65535x65535 pixels, and expects an error from each.
func TestSheetsRefuseImagesTheyCannotRead(t *testing.T) {
	for name, data := range map[string][]byte{"empty pitm AVIF": imagestest.EmptyPitm(), "wrapped box AVIF": imagestest.WrappedBox(),
		"oversized PNG": imagestest.PNGHeader(65535, 65535)} {
		if _, err := Decode(data); err == nil {
			t.Errorf("%s: Decode returned no error", name)
		}
		if _, err := Thumb(data); err == nil {
			t.Errorf("%s: Thumb returned no error", name)
		}
	}
}

// TestSheetsReadValidImages verifies that a valid two-frame PNG sheet decodes to its grid and thumbnails to a PNG.
func TestSheetsReadValidImages(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 2*FrameW, FrameH))); err != nil {
		t.Fatal(err)
	}
	sheet, err := Decode(encoded.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if cols, rows := sheet.Size(); cols != 2 || rows != 1 {
		t.Errorf("Decode() grid = %dx%d, want 2x1", cols, rows)
	}
	thumb, err := Thumb(encoded.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if config, err := png.DecodeConfig(bytes.NewReader(thumb)); err != nil || config.Width != ThumbW {
		t.Errorf("Thumb() = %+v, %v, want a PNG %d pixels wide", config, err, ThumbW)
	}
}

// TestSheetsReadAVIF verifies that a two-frame AVIF sheet, as a sheet fetched from an index may be, decodes to its grid and thumbnails.
func TestSheetsReadAVIF(t *testing.T) {
	var encoded bytes.Buffer
	if err := avif.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 2*FrameW, FrameH))); err != nil {
		t.Fatal(err)
	}
	sheet, err := Decode(encoded.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if cols, rows := sheet.Size(); cols != 2 || rows != 1 {
		t.Errorf("Decode() grid = %dx%d, want 2x1", cols, rows)
	}
	if _, err := Thumb(encoded.Bytes()); err != nil {
		t.Errorf("Thumb() = %v, want a thumbnail", err)
	}
}
