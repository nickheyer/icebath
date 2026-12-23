package hatch

import (
	"bytes"
	"image"
	"image/png"
	"testing"

	"github.com/gen2brain/avif"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// Verifies the sheet heights count the rows RowSpecs and LookSpecs lay out.
func TestSheetHeightsCountTheLaidOutRows(t *testing.T) {
	if len(RowSpecs) != atlasRows || len(LookSpecs) != lookRows {
		t.Errorf("RowSpecs has %d rows and LookSpecs %d, want %d and %d", len(RowSpecs), len(LookSpecs), atlasRows, lookRows)
	}
}

// TestDecodeRefusesImagesItCannotRead feeds decode AVIF files with boxes that make the AVIF reader panic and a PNG header declaring
// 65535x65535 pixels, and expects an error from each, while a valid PNG and a valid AVIF, as a generated image may be, decode at
// their own size.
func TestDecodeRefusesImagesItCannotRead(t *testing.T) {
	for name, data := range map[string][]byte{"empty pitm AVIF": imagestest.EmptyPitm(), "wrapped box AVIF": imagestest.WrappedBox(),
		"oversized PNG": imagestest.PNGHeader(65535, 65535)} {
		if _, err := decode(data); err == nil {
			t.Errorf("%s: decode returned no error", name)
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 4, 3))); err != nil {
		t.Fatal(err)
	}
	if img, err := decode(encoded.Bytes()); err != nil || img.Rect.Dx() != 4 || img.Rect.Dy() != 3 {
		t.Errorf("decode(valid PNG) = %v, %v, want a 4x3 image", img, err)
	}
	encoded.Reset()
	if err := avif.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 6, 4))); err != nil {
		t.Fatal(err)
	}
	if img, err := decode(encoded.Bytes()); err != nil || img.Rect.Dx() != 6 || img.Rect.Dy() != 4 {
		t.Errorf("decode(valid AVIF) = %v, %v, want a 6x4 image", img, err)
	}
}
