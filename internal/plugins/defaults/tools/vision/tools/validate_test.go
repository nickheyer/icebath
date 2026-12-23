package tools

import (
	"bytes"
	"compress/lzw"
	"context"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// allocated returns the bytes the Go heap allocated while fn ran.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestAnimationsPastThePixelBoundAreRefusedBeforeDecoding feeds validate a GIF of five one-color 5000x5000 images and an animated PNG
// and WebP of two 8000x8000 frames. The frames of each pass maxFramePixels together, so validate must refuse each with the aggregate
// message while the Go heap grows by less than one decoded frame.
func TestAnimationsPastThePixelBoundAreRefusedBeforeDecoding(t *testing.T) {
	for _, c := range []struct {
		name, mime string
		data       []byte
		frame      uint64
		want       string
	}{
		{"GIF", "image/gif", imagestest.GIFFrames(5000, 5000, 5), 5000 * 5000, "would reach 125000000 at frame 5, exceeding the maximum 100000000."},
		{"animated PNG", "image/png", imagestest.AnimatedPNG(8000, 8000, 2), 8000 * 8000, "would reach 128000000 at frame 2, exceeding the maximum 100000000."},
		{"animated WebP", "image/webp", imagestest.AnimatedWebP(8000, 8000, 2), 8000 * 8000 * 4, "would reach 128000000 at frame 2, exceeding the maximum 100000000."},
	} {
		var err error
		if n := allocated(func() { err = validate(c.data, c.mime) }); n >= c.frame {
			t.Errorf("%s: validate allocated %d bytes, one frame is %d", c.name, n, c.frame)
		}
		if err == nil || !strings.HasPrefix(err.Error(), "Image validation rejected animation: aggregate decoded pixel count") ||
			!strings.HasSuffix(err.Error(), c.want) {
			t.Errorf("%s: validate returned %v, want the aggregate refusal ending %q", c.name, err, c.want)
		}
	}
}

// TestAnimationsPastTheFrameCountAreRefused feeds validate a GIF of maxFrames+1 small images and expects the frame count refusal.
func TestAnimationsPastTheFrameCountAreRefused(t *testing.T) {
	want := "Image validation rejected animation: frame 101 exceeds the maximum 100 validated frames."
	if err := validate(imagestest.GIFFrames(2, 2, maxFrames+1), "image/gif"); err == nil || err.Error() != want {
		t.Errorf("validate returned %v, want %q", err, want)
	}
}

// TestValidateDecodesEveryGIFImage verifies that a valid three-image GIF passes, and that a GIF with a third image indexing past the
// color table is refused although its first image decodes.
func TestValidateDecodesEveryGIFImage(t *testing.T) {
	palette := color.Palette{color.Black, color.White}
	all := &gif.GIF{Delay: make([]int, 3)}
	for i := range 3 {
		frame := image.NewPaletted(image.Rect(0, 0, 4, 4), palette)
		frame.Pix[i] = 1
		all.Image = append(all.Image, frame)
	}
	var encoded bytes.Buffer
	if err := gif.EncodeAll(&encoded, all); err != nil {
		t.Fatal(err)
	}
	if err := validate(encoded.Bytes(), "image/gif"); err != nil {
		t.Fatalf("validate returned %v for a valid GIF", err)
	}
	var pixels bytes.Buffer
	w := lzw.NewWriter(&pixels, lzw.LSB, 2)
	w.Write(bytes.Repeat([]byte{3}, 16))
	w.Close()
	outside := append(append([]byte{0x2c, 0, 0, 0, 0, 4, 0, 4, 0, 0, 2, byte(pixels.Len())}, pixels.Bytes()...), 0)
	two := imagestest.GIFFrames(4, 4, 2)
	broken := append(append(bytes.Clone(two[:len(two)-1]), outside...), 0x3b)
	want := "Image could not be fully decoded: gif: invalid pixel value (frame 3)"
	if err := validate(broken, "image/gif"); err == nil || err.Error() != want {
		t.Errorf("validate returned %v for a GIF whose third image is broken, want %q", err, want)
	}
}

// TestNormalizeRefusesUnsafeSVGBeforeRasterizing verifies that SVGs with external file references or oversized canvases are rejected
// by normalize before any rasterizer or sandbox runs (call is nil so reaching rasterize would fail).
func TestNormalizeRefusesUnsafeSVGBeforeRasterizing(t *testing.T) {
	r := &registrant{}
	for _, tc := range []struct {
		name string
		svg  string
	}{
		{"external file reference", `<svg xmlns="http://www.w3.org/2000/svg" width="200" height="200"><image href="file:///etc/hostname" width="200" height="200"/></svg>`},
		{"oversized declared canvas", `<svg xmlns="http://www.w3.org/2000/svg" width="40000" height="40000"/>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := r.normalize(context.Background(), nil, []byte(tc.svg), "image/svg+xml")
			var refused *prepError
			if !errors.As(err, &refused) {
				t.Fatalf("normalize returned %v, want *prepError", err)
			}
			if !strings.HasPrefix(refused.Error(), "Refused SVG image:") {
				t.Fatalf("unexpected refusal message: %q", refused.Error())
			}
		})
	}
}
