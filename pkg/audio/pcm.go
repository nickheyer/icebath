package audio

import (
	"encoding/binary"
	"math"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

// Encoding is how samples are written as bytes.
type Encoding string

const (
	// S16 is 16-bit signed little-endian PCM
	S16 Encoding = "s16le"
	// F32 is 32-bit float little-endian PCM from -1 to 1
	F32 Encoding = "f32le"
	// MuLaw is G.711 mu-law, 8 bits a sample
	MuLaw Encoding = "mulaw"
	// ALaw is G.711 A-law, 8 bits a sample
	ALaw Encoding = "alaw"
)

// width returns the number of bytes of one sample.
func (e Encoding) width() int {
	switch e {
	case F32:
		return 4
	case MuLaw, ALaw:
		return 1
	}
	return 2
}

// Decode turns whole samples of data into 16-bit samples, interleaved as they were. A trailing partial sample is ignored, and an
// unknown encoding decodes as S16.
func Decode(encoding Encoding, data []byte) []int16 {
	width := encoding.width()
	out := make([]int16, len(data)/width)
	for i := range out {
		switch encoding {
		case F32:
			v := float64(math.Float32frombits(binary.LittleEndian.Uint32(data[4*i:])))
			if math.IsNaN(v) {
				v = 0
			}
			out[i] = int16(min(1, max(-1, v)) * 32767)
		case MuLaw:
			out[i] = ulawToLinear(data[i])
		case ALaw:
			out[i] = alawToLinear(data[i])
		default:
			out[i] = int16(binary.LittleEndian.Uint16(data[2*i:]))
		}
	}
	return out
}

// Encode writes samples in encoding.
func Encode(encoding Encoding, samples []int16) []byte {
	out := make([]byte, len(samples)*encoding.width())
	for i, v := range samples {
		switch encoding {
		case F32:
			binary.LittleEndian.PutUint32(out[4*i:], math.Float32bits(float32(v)/32768))
		case MuLaw:
			out[i] = linearToUlaw(v)
		case ALaw:
			out[i] = linearToAlaw(v)
		default:
			binary.LittleEndian.PutUint16(out[2*i:], uint16(v))
		}
	}
	return out
}

// Mono averages interleaved channels into one. One channel or fewer returns samples unchanged.
func Mono(samples []int16, channels int) []int16 {
	if channels <= 1 {
		return samples
	}
	out := make([]int16, len(samples)/channels)
	for i := range out {
		sum := 0
		for _, v := range samples[i*channels : (i+1)*channels] {
			sum += int(v)
		}
		out[i] = int16(sum / channels)
	}
	return out
}

// G.711 segment ends of the 13-bit A-law and 14-bit mu-law domains.
var (
	alawEnds = [8]int{0x1F, 0x3F, 0x7F, 0xFF, 0x1FF, 0x3FF, 0x7FF, 0xFFF}
	ulawEnds = [8]int{0x3F, 0x7F, 0xFF, 0x1FF, 0x3FF, 0x7FF, 0xFFF, 0x1FFF}
)

// G.711 mu-law bias and clip in the 14-bit domain.
const (
	ulawBias = 0x84
	ulawClip = 8159
)

// segment returns the index of the first segment end at or above v, or 8 when v is beyond every segment.
func segment(v int, ends [8]int) int {
	for i, end := range ends {
		if v <= end {
			return i
		}
	}
	return len(ends)
}

// linearToAlaw encodes one sample as G.711 A-law.
func linearToAlaw(sample int16) byte {
	pcm := int(sample) >> 3
	mask := 0xD5
	if pcm < 0 {
		mask = 0x55
		pcm = -pcm - 1
	}
	seg := segment(pcm, alawEnds)
	if seg >= 8 {
		return byte(0x7F ^ mask)
	}
	value := seg << 4
	if seg < 2 {
		value |= (pcm >> 1) & 0x0F
	} else {
		value |= (pcm >> seg) & 0x0F
	}
	return byte(value ^ mask)
}

// alawToLinear decodes one G.711 A-law byte.
func alawToLinear(code byte) int16 {
	a := int(code ^ 0x55)
	t := (a & 0x0F) << 4
	switch seg := (a & 0x70) >> 4; seg {
	case 0:
		t += 8
	case 1:
		t += 0x108
	default:
		t += 0x108
		t <<= seg - 1
	}
	if a&0x80 != 0 {
		return int16(t)
	}
	return int16(-t)
}

// linearToUlaw encodes one sample as G.711 mu-law.
func linearToUlaw(sample int16) byte {
	pcm := int(sample) >> 2
	mask := 0xFF
	if pcm < 0 {
		pcm = -pcm
		mask = 0x7F
	}
	pcm = min(pcm, ulawClip) + ulawBias>>2
	seg := segment(pcm, ulawEnds)
	if seg >= 8 {
		return byte(0x7F ^ mask)
	}
	return byte(((seg << 4) | ((pcm >> (seg + 1)) & 0x0F)) ^ mask)
}

// ulawToLinear decodes one G.711 mu-law byte.
func ulawToLinear(code byte) int16 {
	u := int(^code)
	t := ((u & 0x0F) << 3) + ulawBias
	t <<= (u & 0x70) >> 4
	if u&0x80 != 0 {
		return int16(ulawBias - t)
	}
	return int16(t - ulawBias)
}

// Normalizer turns a stream in any supported encoding, rate and channel count into mono 16-bit samples at one rate, carrying
// partial samples and partial frames from one piece to the next.
type Normalizer struct {
	encoding Encoding
	channels int
	resample *speech.Resampler
	carry    []byte
	spare    []int16
}

// NewNormalizer returns a normalizer of encoding at rate with channels into mono at to. A rate of 0 or less means to, and fewer than one
// channel means one.
func NewNormalizer(encoding Encoding, rate, channels, to int) *Normalizer {
	if rate <= 0 {
		rate = to
	}
	return &Normalizer{encoding: encoding, channels: max(1, channels), resample: speech.NewResampler(rate, to)}
}

// Push takes the next piece of the stream and returns the samples it completes.
func (n *Normalizer) Push(data []byte) []int16 {
	data = append(n.carry, data...)
	width := n.encoding.width()
	whole := len(data) - len(data)%width
	n.carry = append([]byte(nil), data[whole:]...)
	samples := append(n.spare, Decode(n.encoding, data[:whole])...)
	framed := len(samples) - len(samples)%n.channels
	n.spare = append([]int16(nil), samples[framed:]...)
	mono := Mono(samples[:framed], n.channels)
	if len(mono) == 0 {
		return nil
	}
	return vad.Samples(n.resample.Resample(vad.Bytes(mono)))
}

// Blocks cuts a stream of samples into blocks of one size.
type Blocks struct {
	size int
	rest []int16
}

// NewBlocks returns a cutter of blocks of size samples, at least one.
func NewBlocks(size int) *Blocks {
	return &Blocks{size: max(1, size)}
}

// Push takes the next samples of the stream and returns every block they complete, in order.
func (b *Blocks) Push(samples []int16) [][]int16 {
	b.rest = append(b.rest, samples...)
	var out [][]int16
	for len(b.rest) >= b.size {
		out = append(out, append([]int16(nil), b.rest[:b.size]...))
		b.rest = b.rest[b.size:]
	}
	b.rest = append([]int16(nil), b.rest...)
	return out
}

// Flush returns what is left, shorter than one block, and clears it.
func (b *Blocks) Flush() []int16 {
	rest := b.rest
	b.rest = nil
	return rest
}

// Converter turns a stream of mono 16-bit PCM at one rate into another encoding, rate and channel count.
type Converter struct {
	encoding Encoding
	channels int
	resample *speech.Resampler
	carry    []byte
}

// NewConverter returns a converter of mono PCM at from into encoding at rate with channels. A rate of 0 or less keeps from, and fewer
// than one channel means one, so mono is copied into each channel.
func NewConverter(from int, encoding Encoding, rate, channels int) *Converter {
	if rate <= 0 {
		rate = from
	}
	return &Converter{encoding: encoding, channels: max(1, channels), resample: speech.NewResampler(from, rate)}
}

// Push takes the next piece of the stream and returns it converted, carrying a partial sample to the next piece.
func (c *Converter) Push(pcm []byte) []byte {
	pcm = append(c.carry, pcm...)
	whole := len(pcm) - len(pcm)%2
	c.carry = append([]byte(nil), pcm[whole:]...)
	if whole == 0 {
		return nil
	}
	samples := vad.Samples(c.resample.Resample(pcm[:whole]))
	if c.channels > 1 {
		spread := make([]int16, 0, len(samples)*c.channels)
		for _, v := range samples {
			for range c.channels {
				spread = append(spread, v)
			}
		}
		samples = spread
	}
	return Encode(c.encoding, samples)
}
