package generate

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// TestShrinkKeepsSourcesItCannotRead feeds the shrinker AVIF files with boxes that make the AVIF reader panic, a PNG header declaring
// 65535x65535 pixels and a 15000x15000 PNG with image data that a decoder with no pixel bound would allocate, and expects each source image
// back unchanged.
func TestShrinkKeepsSourcesItCannotRead(t *testing.T) {
	for name, data := range map[string][]byte{"empty pitm AVIF": imagestest.EmptyPitm(), "wrapped box AVIF": imagestest.WrappedBox(),
		"oversized PNG header": imagestest.PNGHeader(65535, 65535), "oversized PNG": imagestest.PNGBomb(15000, 15000)} {
		source := generation.DataURL(generation.Sniff(data), data)
		if got := shrink(source, 1); got != source {
			t.Errorf("%s: shrink returned %.60q, want the source unchanged", name, got)
		}
	}
}

// TestShrinkDownscalesReadableSources verifies that a valid opaque PNG over budget is read and comes back as a JPEG whose long edge
// is at the 256-pixel floor.
func TestShrinkDownscalesReadableSources(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 600, 400))
	for y := range 400 {
		for x := range 600 {
			img.Set(x, y, color.NRGBA{uint8(x), uint8(y), uint8(x ^ y), 0xff})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	got := shrink(generation.DataURL("image/png", encoded.Bytes()), 1)
	data, kind, err := generation.Inline(got)
	if err != nil || kind != "image/jpeg" {
		t.Fatalf("shrink returned %.60q, want a JPEG data URL", got)
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if side := max(config.Width, config.Height); side > floor || side < floor*3/4 {
		t.Errorf("shrink returned a %dx%d JPEG, want its long edge just under %d pixels", config.Width, config.Height, floor)
	}
}
