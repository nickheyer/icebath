package tools

import (
	"bytes"
	"image"
	"image/png"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// TestVisionShrinkKeepsCapturesItCannotRead feeds the vision downscaler captures with boxes that make the AVIF reader panic, a PNG header
// declaring 65535x65535 pixels and a 15000x15000 PNG with image data that a decoder with no pixel bound would allocate, and expects each
// capture back unchanged with no scaling note while the Go heap grows by less than 64 MiB.
func TestVisionShrinkKeepsCapturesItCannotRead(t *testing.T) {
	for name, raw := range map[string][]byte{"empty pitm AVIF": imagestest.EmptyPitm(), "wrapped box AVIF": imagestest.WrappedBox(),
		"oversized PNG header": imagestest.PNGHeader(65535, 65535), "oversized PNG": imagestest.PNGBomb(15000, 15000)} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got, note := shrink(raw, ".png")
		runtime.ReadMemStats(&after)
		if !bytes.Equal(got, raw) || note != "" {
			t.Errorf("%s: shrink returned %d bytes and note %q, want the capture unchanged", name, len(got), note)
		}
		if grew := after.TotalAlloc - before.TotalAlloc; grew >= 64<<20 {
			t.Errorf("%s: shrink allocated %d bytes", name, grew)
		}
	}
}

// TestVisionShrinkDownscalesLargeCaptures verifies that a valid capture wider than maxVisionSide is scaled to it, with a note on
// mapping coordinates back.
func TestVisionShrinkDownscalesLargeCaptures(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 2*maxVisionSide, maxVisionSide))); err != nil {
		t.Fatal(err)
	}
	got, note := shrink(encoded.Bytes(), ".png")
	config, err := png.DecodeConfig(bytes.NewReader(got))
	if err != nil {
		t.Fatal(err)
	}
	if config.Width != maxVisionSide || config.Height != maxVisionSide/2 || !strings.Contains(note, "coordinates you report by 2.00") {
		t.Errorf("shrink returned a %dx%d PNG with note %q, want %dx%d with a 2.00 factor", config.Width, config.Height, note, maxVisionSide,
			maxVisionSide/2)
	}
}
