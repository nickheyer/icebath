package hatchery

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
	"github.com/lotekrelay/icebath/v2/pkg/pet"
	"github.com/lotekrelay/icebath/v2/pkg/pet/hatch"
)

// TestRowFramesAreBounded saves a row's frames in a hatch folder and expects them loaded, then replaces the last with a PNG whose
// header declares more pixels than pet.MaxPixels, with image data a decoder with no pixel bound would allocate, and expects no frames
// while the Go heap grows by less than 64 MiB.
func TestRowFramesAreBounded(t *testing.T) {
	const id = "0123456789abcdef"
	h := &Hatchery{dir: t.TempDir()}
	state := hatch.RowSpecs[0].State
	count := hatch.FramesOf(state)
	if err := os.MkdirAll(h.folder(id), 0o700); err != nil {
		t.Fatal(err)
	}
	var frame bytes.Buffer
	if err := png.Encode(&frame, image.NewNRGBA(image.Rect(0, 0, pet.FrameW, pet.FrameH))); err != nil {
		t.Fatal(err)
	}
	for i := range count {
		if err := os.WriteFile(filepath.Join(h.folder(id), rowFile(state, i)), frame.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if frames := h.frames(id, state); len(frames) != count {
		t.Fatalf("frames() = %d frames, want %d", len(frames), count)
	}
	if err := os.WriteFile(filepath.Join(h.folder(id), rowFile(state, count-1)), imagestest.PNGBomb(12000, 12000), 0o600); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	frames := h.frames(id, state)
	runtime.ReadMemStats(&after)
	if frames != nil {
		t.Errorf("frames() = %d frames, want nil for a row with a crafted frame", len(frames))
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew >= 64<<20 {
		t.Errorf("frames() allocated %d bytes", grew)
	}
}
