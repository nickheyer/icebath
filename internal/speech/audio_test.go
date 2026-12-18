package speech

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// TestParseWave verifies valid PCM WAV parsing, invalid rate/header rejection, overflow protection,
// and frame-aligned truncation when declared data size exceeds the file.
func TestParseWave(t *testing.T) {
	valid := WAV([]byte{1, 2, 3, 4}, 16000, 1, 2)
	w, err := ParseWave(valid)
	if err != nil || w.Rate != 16000 || w.Channels != 1 || w.Width != 2 || !bytes.Equal(w.Frames, []byte{1, 2, 3, 4}) {
		t.Fatalf("ParseWave(valid) = (%+v, %v)", w, err)
	}

	// Reject zero sample rate cleanly.
	zeroRate := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(zeroRate[24:28], 0)
	if _, err := ParseWave(zeroRate); err == nil {
		t.Fatal("ParseWave accepted Rate == 0, want error")
	}

	// Reject zero channel count cleanly.
	zeroChannels := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint16(zeroChannels[22:24], 0)
	if _, err := ParseWave(zeroChannels); err == nil {
		t.Fatal("ParseWave accepted Channels == 0, want error")
	}

	// Reject oversized 32-bit fmt chunk headers without panicking or looping.
	for _, badSize := range []uint32{0x80000000, 0xFFFFFFFF} {
		buf := append([]byte(nil), valid...)
		binary.LittleEndian.PutUint32(buf[16:20], badSize)
		if _, err := ParseWave(buf); err == nil {
			t.Fatalf("ParseWave accepted oversized fmt chunk 0x%x", badSize)
		}
	}

	// Declared data size larger than file bytes must clamp Frames to the frame-aligned remainder.
	stereo := WAV([]byte{10, 20, 30, 40, 50, 60, 70}, 16000, 2, 2) // 4-byte frames; 7 bytes -> 4 aligned bytes
	// Bump both RIFF size and data chunk size past the actual buffer length.
	binary.LittleEndian.PutUint32(stereo[4:8], 1024)
	binary.LittleEndian.PutUint32(stereo[40:44], 512)
	clamped, err := ParseWave(stereo)
	if err != nil {
		t.Fatalf("ParseWave(truncated data) error = %v", err)
	}
	if want := []byte{10, 20, 30, 40}; !bytes.Equal(clamped.Frames, want) {
		t.Fatalf("clamped Frames = %v, want aligned %v", clamped.Frames, want)
	}
}

// TestResamplerGuardsInvalidRates verifies Resampler leaves audio unchanged for zero or negative rates
// and downsamples valid input cleanly.
func TestResamplerGuardsInvalidRates(t *testing.T) {
	pcm := make([]byte, 320)
	for i := range pcm {
		pcm[i] = byte(i)
	}
	if got := NewResampler(0, 16000).Resample(pcm); !bytes.Equal(got, pcm) {
		t.Fatalf("zero source rate altered buffer: len=%d", len(got))
	}
	if got := NewResampler(-16000, 16000).Resample(pcm); !bytes.Equal(got, pcm) {
		t.Fatalf("negative source rate altered buffer: len=%d", len(got))
	}
	if got := NewResampler(24000, 0).Resample(pcm); !bytes.Equal(got, pcm) {
		t.Fatalf("zero target rate altered buffer: len=%d", len(got))
	}
	if got := NewResampler(24000, -1).Resample(pcm); !bytes.Equal(got, pcm) {
		t.Fatalf("negative target rate altered buffer: len=%d", len(got))
	}

	// 48 kHz -> 16 kHz (3:1): 150 samples (300 bytes) downsample to 50 samples (100 bytes).
	down := NewResampler(48000, 16000).Resample(make([]byte, 300))
	if len(down) != 100 {
		t.Fatalf("48k->16k resampled length = %d, want 100", len(down))
	}
}

// A silencedetect report gives the middle of each silence, a silence starting before the audio counting from zero.
func TestSilenceMidpointsAreRead(t *testing.T) {
	report := "[silencedetect @ 0x1] silence_start: 1\n[silencedetect @ 0x1] silence_end: 3 | silence_duration: 2\n" +
		"[silencedetect @ 0x1] silence_start: -0.5\n[silencedetect @ 0x1] silence_end: 1.5 | silence_duration: 2\n"
	got := midpoints(report)
	if len(got) != 2 || got[0] != 2 || got[1] != 0.75 {
		t.Errorf("midpoints = %v, want [2 0.75]", got)
	}
}
