package cua

import (
	"encoding/base64"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/images/imagestest"
)

// TestScreenshotMetricsReadOnlyHeaders verifies that screenshots with boxes that make the AVIF reader panic keep the dimensions the driver
// reported, and that a PNG reports the size its header declares.
func TestScreenshotMetricsReadOnlyHeaders(t *testing.T) {
	for name, broken := range map[string][]byte{"empty pitm AVIF": imagestest.EmptyPitm(), "wrapped box AVIF": imagestest.WrappedBox()} {
		malformed := base64.StdEncoding.EncodeToString(broken)
		if size, width, height := metrics(malformed, 1280, 800); size != len(broken) || width != 1280 || height != 800 {
			t.Errorf("metrics(%s) = %d, %d, %d, want %d, 1280, 800", name, size, width, height, len(broken))
		}
	}
	header := imagestest.PNGHeader(1920, 1080)
	if size, width, height := metrics(base64.StdEncoding.EncodeToString(header), 1280, 800); size != len(header) || width != 1920 ||
		height != 1080 {
		t.Errorf("metrics(PNG header) = %d, %d, %d, want %d, 1920, 1080", size, width, height, len(header))
	}
}
