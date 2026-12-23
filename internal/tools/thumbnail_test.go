package tools

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// TestThumbnailRefusesImagesItCannotRead feeds Thumbnail AVIF files with boxes that make the AVIF reader panic, a PNG header declaring
// 65535x65535 pixels and a 15000x15000 PNG with image data, and expects no thumbnail for any of them.
func TestThumbnailRefusesImagesItCannotRead(t *testing.T) {
	for name, data := range map[string][]byte{"empty pitm AVIF": imagestest.EmptyPitm(), "wrapped box AVIF": imagestest.WrappedBox(),
		"oversized PNG header": imagestest.PNGHeader(65535, 65535), "oversized PNG": imagestest.PNGBomb(15000, 15000)} {
		if small, mime := Thumbnail(data); small != nil || mime != "" {
			t.Errorf("%s: Thumbnail returned %d bytes of %q, want nothing", name, len(small), mime)
		}
	}
}

// TestThumbnailScalesReadableImages verifies that a valid opaque PNG becomes a JPEG thumbnail whose long edge is thumbnailSide.
func TestThumbnailScalesReadableImages(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 300, 200))
	for y := range 200 {
		for x := range 300 {
			img.Set(x, y, color.NRGBA{uint8(x), uint8(y), 0x80, 0xff})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	small, mime := Thumbnail(encoded.Bytes())
	if mime != "image/jpeg" {
		t.Fatalf("Thumbnail returned %q, want image/jpeg", mime)
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(small))
	if err != nil {
		t.Fatal(err)
	}
	if config.Width != thumbnailSide || config.Height != 200*thumbnailSide/300 {
		t.Errorf("Thumbnail is %dx%d, want %dx%d", config.Width, config.Height, thumbnailSide, 200*thumbnailSide/300)
	}
}
