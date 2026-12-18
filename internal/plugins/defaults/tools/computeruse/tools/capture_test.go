package tools

import (
	"bytes"
	"image"
	"image/png"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/images/imagestest"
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

// TestReadSummaryParsesTheCaptureText verifies that a capture summary gives its mode, size, app, window title, element count with
// thousands separators, elements and unchanged marker, ignoring lines before the header and notes, and that text without a header is
// not a summary.
func TestReadSummaryParsesTheCaptureText(t *testing.T) {
	text := "Captured.\ncapture mode=som 1440x900 app=Safari window='Start Page'\n1,204 interactable elements:\n" +
		"  (element tree with untruncated labels saved to /tmp/elements.json)\n  #1 AXButton 'Back' @ (0, 0, 20, 20)\n" +
		"  #2 AXTextField 'Search or enter website' @ (10, 10, 400, 30)\n  (" + unchangedNote + ", so the image is omitted to save context.)"
	want := Screen{Mode: "som", App: "Safari", Title: "Start Page", Width: 1440, Height: 900, Total: 1204, Unchanged: true,
		Elements: []Control{{Index: 1, Role: "AXButton", Label: "Back"}, {Index: 2, Role: "AXTextField", Label: "Search or enter website"}}}
	if got, found := ReadSummary(text); !found || !reflect.DeepEqual(got, want) {
		t.Errorf("ReadSummary = %+v, %v, want %+v", got, found, want)
	}
	if _, found := ReadSummary("2 interactable elements:\n  #1 AXButton 'Back' @ (0, 0, 20, 20)"); found {
		t.Error("ReadSummary found a summary in text without a capture header")
	}
}
