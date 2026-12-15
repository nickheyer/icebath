package app

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"runtime"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/images/imagestest"
)

// TestLooksAreBoundedAndCropped verifies that a look image with a header that declares more pixels than pet.MaxPixels, with image data a
// decoder with no pixel bound would allocate, is skipped while the Go heap grows by less than 64 MiB, and that a valid look is cropped
// to its opaque part.
func TestLooksAreBoundedAndCropped(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	w, h, pixels := looked(imagestest.PNGBomb(12000, 12000))
	runtime.ReadMemStats(&after)
	if pixels != nil || w != 0 || h != 0 {
		t.Errorf("looked(12000x12000 PNG) = %d, %d, %d bytes, want nothing", w, h, len(pixels))
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew >= 64<<20 {
		t.Errorf("looked(12000x12000 PNG) allocated %d bytes", grew)
	}
	img := image.NewNRGBA(image.Rect(0, 0, 10, 8))
	for y := 2; y < 5; y++ {
		for x := 3; x < 7; x++ {
			img.Set(x, y, color.NRGBA{R: 0xff, A: 0xff})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	if w, h, pixels := looked(encoded.Bytes()); w != 4 || h != 3 || len(pixels) != 4*3*4 {
		t.Errorf("looked(valid PNG) = %d, %d, %d bytes, want the 4x3 opaque part", w, h, len(pixels))
	}
}
