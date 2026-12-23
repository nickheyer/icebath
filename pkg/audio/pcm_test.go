package audio

import (
	"encoding/binary"
	"math"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

func TestG711KnownCodes(t *testing.T) {
	for code, want := range map[byte]int16{0xFF: 0, 0x7F: 0, 0x80: 32124, 0x00: -32124} {
		if got := Decode(MuLaw, []byte{code}); got[0] != want {
			t.Errorf("mu-law %#x decodes to %d, want %d", code, got[0], want)
		}
	}
	for code, want := range map[byte]int16{0xD5: 8, 0x55: -8, 0xAA: 32256, 0x2A: -32256} {
		if got := Decode(ALaw, []byte{code}); got[0] != want {
			t.Errorf("A-law %#x decodes to %d, want %d", code, got[0], want)
		}
	}
}

func TestG711RoundTrips(t *testing.T) {
	for _, encoding := range []Encoding{MuLaw, ALaw} {
		for v := -32768; v <= 32767; v += 37 {
			sample := int16(v)
			back := Decode(encoding, Encode(encoding, []int16{sample}))[0]
			// G.711 keeps 4 bits of mantissa, so the error grows with the level up to a sixteenth of it, plus the bias.
			if diff := abs(int(back) - v); diff > max(16, abs(v)/16+132) {
				t.Fatalf("%s: %d came back as %d", encoding, v, back)
			}
		}
	}
}

func TestF32(t *testing.T) {
	data := make([]byte, 12)
	binary.LittleEndian.PutUint32(data[0:], math.Float32bits(2))
	binary.LittleEndian.PutUint32(data[4:], math.Float32bits(-0.5))
	binary.LittleEndian.PutUint32(data[8:], math.Float32bits(float32(math.NaN())))
	if got := Decode(F32, data); !slices.Equal(got, []int16{32767, -16383, 0}) {
		t.Fatalf("Decode(F32) = %v, want clipping at 1, half scale and NaN as silence", got)
	}
	if got := Decode(F32, Encode(F32, []int16{-32768, 0, 16384})); !slices.Equal(got, []int16{-32767, 0, 16383}) {
		t.Fatalf("an F32 round trip gave %v", got)
	}
	if got := Decode(F32, []byte{1, 2, 3}); len(got) != 0 {
		t.Fatalf("a partial sample decoded to %v", got)
	}
}

func TestMono(t *testing.T) {
	if got := Mono([]int16{100, 300, -50, 50, 7}, 2); !slices.Equal(got, []int16{200, 0}) {
		t.Fatalf("Mono(stereo) = %v, want each frame averaged and the partial frame dropped", got)
	}
	in := []int16{1, 2, 3}
	if got := Mono(in, 1); !slices.Equal(got, in) {
		t.Fatalf("Mono(mono) = %v, want it unchanged", got)
	}
}

func TestNormalizerCarriesAcrossPieces(t *testing.T) {
	// One second of stereo 48 kHz audio whose left channel is 900 and right channel 1100 averages to 1000 at 16 kHz.
	frames := make([]int16, 0, 2*48000)
	for range 48000 {
		frames = append(frames, 900, 1100)
	}
	data := vad.Bytes(frames)
	n := NewNormalizer(S16, 48000, 2, 16000)
	var out []int16
	for start := 0; start < len(data); start += 777 {
		out = append(out, n.Push(data[start:min(start+777, len(data))])...)
	}
	if len(out) < 15990 || len(out) > 16000 {
		t.Fatalf("one second gave %d samples, want about 16000", len(out))
	}
	for i, v := range out {
		if v != 1000 {
			t.Fatalf("sample %d = %d, want 1000", i, v)
		}
	}
	if got := NewNormalizer(S16, 0, 0, 16000).Push(vad.Bytes([]int16{5, 6})); !slices.Equal(got, []int16{5, 6}) {
		t.Fatalf("16 kHz mono passed through as %v", got)
	}
}

func TestNormalizerDecodesMuLaw(t *testing.T) {
	n := NewNormalizer(MuLaw, 16000, 1, 16000)
	if got := n.Push([]byte{0x80, 0x00}); !slices.Equal(got, []int16{32124, -32124}) {
		t.Fatalf("mu-law pieces normalized to %v", got)
	}
}

func TestBlocks(t *testing.T) {
	b := NewBlocks(3)
	got := b.Push([]int16{1, 2, 3, 4})
	if len(got) != 1 || !slices.Equal(got[0], []int16{1, 2, 3}) {
		t.Fatalf("Push = %v, want one block", got)
	}
	got = b.Push([]int16{5, 6, 7, 8})
	if len(got) != 1 || !slices.Equal(got[0], []int16{4, 5, 6}) {
		t.Fatalf("Push = %v, want the block that the carried sample starts", got)
	}
	if rest := b.Flush(); !slices.Equal(rest, []int16{7, 8}) {
		t.Fatalf("Flush = %v, want the two samples left", rest)
	}
}

func TestBlocksKeepsOrder(t *testing.T) {
	b := NewBlocks(4)
	var all []int16
	for _, piece := range [][]int16{{1}, {2, 3, 4, 5, 6}, {7, 8, 9}, {10}} {
		for _, block := range b.Push(piece) {
			if len(block) != 4 {
				t.Fatalf("block %v is not 4 samples", block)
			}
			all = append(all, block...)
		}
	}
	all = append(all, b.Flush()...)
	if !slices.Equal(all, []int16{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}) {
		t.Fatalf("blocks and rest = %v, want the stream in order", all)
	}
	if len(b.Flush()) != 0 {
		t.Fatal("Flush did not clear the rest")
	}
}

func TestConverterToStereoFloat(t *testing.T) {
	// A constant 16 kHz stream converted to 8 kHz F32 stereo keeps its level in both channels.
	c := NewConverter(16000, F32, 8000, 2)
	pcm := vad.Bytes(slices.Repeat([]int16{16384}, 1600))
	out := append(c.Push(pcm[:1001]), c.Push(pcm[1001:])...)
	samples := Decode(F32, out)
	if len(samples) != 2*800 {
		t.Fatalf("100 ms gave %d samples, want 1600 over two channels", len(samples))
	}
	for i, v := range samples {
		if v < 16380 || v > 16384 {
			t.Fatalf("sample %d = %d, want 16384", i, v)
		}
	}
	if same := NewConverter(16000, S16, 0, 0).Push(vad.Bytes([]int16{7, -7})); !slices.Equal(vad.Samples(same), []int16{7, -7}) {
		t.Fatalf("an S16 mono converter at the same rate changed the audio to %v", vad.Samples(same))
	}
}
