package server

import (
	"bytes"
	"image"
	"image/jpeg"
	"image/png"
	"testing"

	"github.com/gen2brain/avif"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// TestAPastedAVIFReachesAModelAsAnImageItReads verifies what the server sends a model for an AVIF image that a client pasted and sent
// unchanged: a PNG with the image's size to a model that reads PNG, a JPEG with that size to a model that reads only JPEG, and the AVIF
// itself to a model that reads AVIF. The server refuses an AVIF with boxes that make a careless reader fail, instead of sending it.
func TestAPastedAVIFReachesAModelAsAnImageItReads(t *testing.T) {
	var encoded bytes.Buffer
	if err := avif.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 6, 4))); err != nil {
		t.Fatal(err)
	}
	pasted := encoded.Bytes()

	mime, fitted, err := fitImage(pasted, "image/avif", []string{"image/png", "image/jpeg"})
	if err != nil || mime != "image/png" {
		t.Fatalf("fitImage(AVIF) for a model that reads PNG = %s, %v, want a PNG", mime, err)
	}
	if shape, err := png.DecodeConfig(bytes.NewReader(fitted)); err != nil || shape.Width != 6 || shape.Height != 4 {
		t.Errorf("the PNG sent for the AVIF is %dx%d (%v), want 6x4", shape.Width, shape.Height, err)
	}

	mime, fitted, err = fitImage(pasted, "image/avif", []string{"image/jpeg"})
	if err != nil || mime != "image/jpeg" {
		t.Fatalf("fitImage(AVIF) for a model that reads only JPEG = %s, %v, want a JPEG", mime, err)
	}
	if shape, err := jpeg.DecodeConfig(bytes.NewReader(fitted)); err != nil || shape.Width != 6 || shape.Height != 4 {
		t.Errorf("the JPEG sent for the AVIF is %dx%d (%v), want 6x4", shape.Width, shape.Height, err)
	}

	mime, fitted, err = fitImage(pasted, "image/avif", []string{"image/avif", "image/png"})
	if err != nil || mime != "image/avif" || !bytes.Equal(fitted, pasted) {
		t.Errorf("fitImage(AVIF) for a model that reads AVIF = %s (%d bytes), %v, want the AVIF unchanged", mime, len(fitted), err)
	}

	for name, broken := range map[string][]byte{"empty pitm": imagestest.EmptyPitm(), "wrapped box": imagestest.WrappedBox()} {
		if mime, _, err := fitImage(broken, "image/avif", []string{"image/png"}); err == nil {
			t.Errorf("fitImage(%s AVIF) = %s, want it refused", name, mime)
		}
	}
}
