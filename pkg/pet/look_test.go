package pet

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"runtime"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// TestLooksAreBoundedAndCropped verifies that a look image with a header that declares more pixels than MaxPixels, with image data a
// decoder with no pixel bound would allocate, is refused while the Go heap grows by less than 64 MiB, and that a valid look reports
// its opaque part.
func TestLooksAreBoundedAndCropped(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	img, box, err := ReadLook(imagestest.PNGBomb(12000, 12000))
	runtime.ReadMemStats(&after)
	if err == nil || img != nil || !box.Empty() {
		t.Errorf("ReadLook(12000x12000 PNG) = %v, %v, %v, want an error", img != nil, box, err)
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew >= 64<<20 {
		t.Errorf("ReadLook(12000x12000 PNG) allocated %d bytes", grew)
	}
	look := image.NewNRGBA(image.Rect(0, 0, 10, 8))
	for y := 2; y < 5; y++ {
		for x := 3; x < 7; x++ {
			look.Set(x, y, color.NRGBA{R: 0xff, A: 0xff})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, look); err != nil {
		t.Fatal(err)
	}
	img, box, err = ReadLook(encoded.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if box != image.Rect(3, 2, 7, 5) || img.Rect.Dx() != 10 || img.Rect.Dy() != 8 {
		t.Errorf("ReadLook(valid PNG) = %v picture with opaque part %v, want 10x8 with (3,2)-(7,5)", img.Rect, box)
	}
}
