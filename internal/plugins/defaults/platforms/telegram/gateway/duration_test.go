package gateway

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// mp4Box builds an MP4 box of kind around body with a 32-bit length.
func mp4Box(kind string, body []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
	return append(append(out, kind...), body...)
}

// movieHeader builds a version 0 mvhd box with the given timescale and duration.
func movieHeader(scale, span uint32) []byte {
	body := make([]byte, 32)
	binary.BigEndian.PutUint32(body[12:], scale)
	binary.BigEndian.PutUint32(body[16:], span)
	return mp4Box("mvhd", body)
}

// mp4File writes data to a temporary file and returns mp4Length's reading of it.
func mp4File(t *testing.T, data []byte) float64 {
	t.Helper()
	path := filepath.Join(t.TempDir(), "clip.m4a")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	return mp4Length(file, int64(len(data)))
}

// TestMP4LengthStaysInsideTheFile verifies that mp4Length reads a movie header, and that deeply nested movie boxes and box lengths
// past the file or the int64 range end the read at once.
func TestMP4LengthStaysInsideTheFile(t *testing.T) {
	head := mp4Box("ftyp", []byte("M4A \x00\x00\x00\x00"))
	if got := mp4File(t, append(head, mp4Box("moov", movieHeader(1000, 5000))...)); got != 5 {
		t.Errorf("mp4Length of a plain file = %v, want 5", got)
	}
	nested := movieHeader(1000, 5000)
	for range 64 {
		nested = mp4Box("moov", nested)
	}
	if got := mp4File(t, append(head, nested...)); got != 0 {
		t.Errorf("mp4Length through 64 nested movie boxes = %v, want 0", got)
	}
	huge := append(binary.BigEndian.AppendUint32(nil, 1), "moov"...)
	huge = binary.BigEndian.AppendUint64(huge, 1<<63+16)
	if got := mp4File(t, append(head, append(huge, movieHeader(1000, 5000)...)...)); got != 0 {
		t.Errorf("mp4Length with a 64-bit length past int64 = %v, want 0", got)
	}
	past := append(binary.BigEndian.AppendUint32(nil, 1<<30), "free"...)
	if got := mp4File(t, append(head, append(past, mp4Box("moov", movieHeader(1000, 5000))...)...)); got != 0 {
		t.Errorf("mp4Length with a box longer than the file = %v, want 0", got)
	}
}
